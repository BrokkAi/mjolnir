# Model-check the sub-agent life cycle: park, unpark, handback and workspace leases

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. Tracking issue: #1805.


## Purpose / Big Picture

A Mjolnir session can start sub-agents ("children"). When a child's turn ends, several parts of Mjolnir act on it at once: the daemon decides whether the parent has been told about the child's result, stops the idle child's worker process to free resources ("park"), restarts it when the parent sends it more work ("unpark"), and stops it for good if its first prompt was refused. Children also share their parent's container and checkout ("borrowers"), so anything that edits that checkout or replaces a worker must first make sure no child is in the middle of a turn ("idle workspace lease").

These protocols have produced at least 81 fixed defects since 2026-09-01, and four more are open (#1744 items 1 to 3 and #1803). Almost every one needed a crash, a daemon restart, a lost reply, or a second operation to land between two steps at an unlucky moment. Ordinary tests rarely hit those orderings.

After this plan, each in-scope decision is made by one pure Rust function in `mj-core` that production code calls. "Pure" means the function does no input or output, reads no clock and draws no random numbers: it takes the current facts and one event and returns a decision or a list of effects for a thin caller to carry out. Because the functions are pure, the Stateright model checker can run the same production functions under every ordering of crashes, restarts, lost replies, worker replacements and concurrent lifecycle operations that the model allows, and print the shortest sequence of steps that breaks a stated property.

A developer sees it working by running `cargo test -p brokk-mj-core child_park_machine`, `cargo test -p brokk-mj-core handback_machine` and `cargo test -p brokk-mj-core borrow_machine`. The property checks pass on the code as it stands after each milestone. Each "mutant" test removes one protecting rule, which reintroduces a past defect such as the one fixed in commit `6d36ecf2c`, and the checker finds a counterexample for the named property and prints it. Each "known-defect" test shows the counterexample for an open defect, such as #1744 item 3 (a child that did its work is stopped and reported as a failed start), until that defect is fixed and the test becomes an ordinary property. Existing daemon, controller, store and worker tests keep passing, because the extraction steps do not change behaviour, persisted formats or wire protocols.


## Progress

- [x] (2026-12-07 18:30Z) Read-only reconnaissance by four child agents: a park/unpark/close/startup-rejection protocol map, a borrower/lease/handback-settlement map, a catalogue of 81 fixed and 8 open defects, and a summary of the existing model conventions. The three substantive reports are committed in `.agents/docs/subagent-lifecycle/`.
- [x] (2026-12-07 19:10Z) Plan written.
- [x] (2026-12-07) Milestone C1 implemented in `.mj/worktrees/child-park`: extraction `25d20f121`, model and base properties `b70b6b1a4`, mutants and known defects `696d38a1e`, lost-stop-reply fault `3af02ab3a`. `child_park_machine` 34 passed and 3 ignored; the 7 default model tests take 0.007 to 1.1 s (474 to 82,605 unique states); 18 property mutants and 2 loop mutants caught; #1744 items 1 to 3 reproduced; affected suites passed (daemon `park` 27, `subagent_input` 3, `delegation` 46, `mailbox` 14, `startup` 53; controller `subagent_park` 20; store `worker_restart` 3).
- [x] (2026-12-07) C1 parent review fix: the housekeeping park admission now reads the gate, the intent, the memory slot and handoff admission in order and stops at the first deferral (`6b82bc899`).
- [ ] Milestone C1b (completed: Park refuses cancellation `7e509372a`, `Waking` dropped `1bea4854b`, #1744 item 3 first cut `51cf985e7`; remaining: the brief receipt must also be found when a later turn finished after the brief, by reading the daemon projection under the barrier when it has caught up with the leased snapshot, see Decision Log; then the #1807 fix after C2 lands, and the wake cap race found by C3).
- [x] (2026-12-07) Milestone C2 implemented in `.mj/worktrees/child-handback` through `79b391183`: worker and daemon extraction, status projections moved to core (`626c3cf6a`), 58 model tests in 17 small models (largest 19,740 states), every listed mutant caught, known defects #1808 and #1809 reproduced, conditional #1810. Affected suites passed (worker `handback` 30, `reporting` 19; daemon `delegation` 46; store `delegation` 6, `mailbox` 30; core `mailbox::delivery_machine` 27). Remaining: merge upstream (two worker files overlap), then review.
- [x] (2026-12-07) Milestone C3 implemented in `.mj/worktrees/child-borrow`: extraction `7076a786b`, model and mutants `db8117883`; 13 mutants caught; default model tests 0.13 s total, deeper 465,206 unique states in 6.5 s. Merged into `master` as `85866ed26`; review round 1 found three P2s (a notice regression in `stop_borrowed_workers`, and two model coverage gaps), all accepted and being fixed in the C3 worktree.
- [ ] Decision point after C3: whether the child-selection part of close and cascade (catalogue rows G5-8 to G5-11) needs its own milestone.
- [ ] Parent integration: review, merge each milestone into `master`, request review, push, check CI.


## Surprises & Discoveries

- Observation: the reconnaissance found several likely defects that no issue tracks yet. They are hypotheses for the model to confirm or refute, not established bugs.
  Evidence (`.agents/docs/subagent-lifecycle/park-protocol-map.md`, sections 1.3, 1.4, 3.2, 3.3, 5):
  Park runs on its own executor (`CancellableProcessExecutor::with_timeout(PARK_TIMEOUT)` in `mj-daemon/src/daemon/subagent_park.rs` around line 267), so a person's close that cancels the Park control is accepted and then ignored; the close waits for the Park to finish.
  Park writes `native_session_id` and then the `Parked` record in two separate transactions, and the `Parked` record is a clone taken when the park began (`mj-controller/src/controller/subagent_park.rs`, `stop_idle_subagent_worker`).
  `lifecycle_starts_committed(Unpark)` is false, so a person's destroy can preempt an Unpark after `begin_subagent_unpark` has committed `Running` and a worker restart intent; whether that leaves an orphaned intent row was not verified.
  A failed wake rolls back to `Parked` only while the daemon stays up; after a crash the child is recovered as `Running` with a dead worker.
  The live-children cap (`ensure_subagent_slot_available`) is checked against a separately loaded snapshot in `unpark_child`, so two concurrent wakes may both pass.
- Observation: `write_workspace_file` (`mj-daemon/src/server_runtime/api.rs` around line 5166) takes an idle lease only on the session it writes to. If that session is a borrower, the parent and sibling borrowers that share the checkout are not fenced. This is the same kind of race `b398b2d6a` fixed for suspend-blocker repair. Not yet shown to be reachable.
  Evidence: `.agents/docs/subagent-lifecycle/lease-handback-map.md`, section 1.4.
- Observation: "is this worker idle enough to replace?" is evaluated at nine sites with two different atomicity regimes and three treatments of queued prompts; `replacement_blockers` (`mj-core/src/activity.rs` around line 769) is a hand-maintained twin of `safe_to_replace_for` (around line 708), and `is_quiet` reads the wall clock.
  Evidence: `.agents/docs/subagent-lifecycle/lease-handback-map.md`, sections 2.1, 2.2, 2.5.
- Observation: the settlement transaction `enqueue_subagent_reports_with_locally_reported` (`mj-store/src/database/delegation.rs` around line 415) inserts already-accepted `mailbox_outbox` rows with raw SQL, so outbox row state has a second writer besides `mj-core/src/mailbox/delivery_machine.rs`.
  Evidence: `.agents/docs/subagent-lifecycle/lease-handback-map.md`, sections 3.1 (D5) and 4.
- Observation: the `wait` tool no longer arms anything; `wait_agents` and `await_children` are decode-only and answer that reports arrive as messages (`mj-daemon/src/server_runtime/api.rs` around line 2288). Past defects about `wait` (catalogue G1-1, G1-2) now apply to the status projection `subagent_status`, not to a wait state.
- Observation: C1's model confirmed #1744 items 1 to 3 and refuted three of the suspected park defects listed above.
  Evidence (`.mj/agents/8ffdd6870300719f78a7192180294710/c1-report.md`, summarized): #1744 item 1 counterexample `ReplaceStart, ReplaceCommit, ForegroundEnter`; item 2 `MemoryWrite, ParkRequest, ParkPrecheck, ParkBarrier, ParkStop`; item 3 `BriefAccept, EndTurn, StartupReject{stale}, FailStart, ParkPrecheck, ParkBarrier, ParkStop`. The ignored Park cancel is real but harmless: the person's close waits for the Park result through `CancelAutomaticAndWait`, so it costs only delay. The two-transaction park write is not a safety defect: a crash between the writes leaves `Running` with a dead worker, the same state as a crash after the stop, and the actor restarts the worker. Post-commit Unpark preemption does not orphan its intent, because the destroy waits for the Unpark result and teardown retires the intent (`64701b233`). The stale-clone `Parked` write cannot overwrite a newer record, because every writer serializes through the lifecycle registry.
- Observation: C1's model found a new defect, now #1807: a child woken for input that never arrives stays `Running` and idle with a live worker, because the coordinator's in-memory `noticed` map skips re-judging a turn it already settled.
  Evidence: known-defect test in `mj-core/src/state/child_park_machine/model.rs`, 23-step counterexample.
- Observation: the pending-park marker (`record_park_started`, `ParkFacts`) and the park follow-up that catalogue rows G2-13 and G3-13 describe no longer exist; `a8c9b9f64` removed them. The surviving rule is that a stopped worker under a `Running` record is recovered by the actor, and C1 pins it with the `NoActorRecovery` mutant. G3-13 moved from C2 to C1 during implementation and is unexpressible for the same reason.
- Observation: C2's model reproduced both suspected handback defects and a third conditional one, all filed. #1808: a daemon-route handback followed by a local retry with a new request ID records two different texts for one turn, because each route deduplicates only its own store. #1809: after a lost peer acknowledgement, once the parent's two 512-entry deduplication windows (`RELAY_RETRY_ID_RETENTION`) evict the key, the daemon's re-enqueue delivers the report twice. #1810 (unconfirmed): a completed turn and a failed-wake terminal identity can share an ordinal, and a delayed reconcile of the first can skip a correction. Both confirmed fixes cross the worker and daemon boundary and need designs, so they stay as known-defect tests. #1803's property holds in the bounded model; the model cannot explain the 11-hour delay, which needs a stuck task, outage or busy parent the model does not represent.
  Evidence: `.mj/agents/00515d303335464634ba780bed6d09e5/c2-report.md`.
- Observation: C3 reproduced a cap race. `begin_subagent_unpark` commits `Running` without re-checking the live-children cap, so two wakes, or a wake and a registration, can both pass a check made on separate snapshots. Registration alone is safe, because its check runs inside the single database writer. C3 also found that the old `replacement_blockers` disagreed with `safe_to_replace_for` for a closed session with a stale barrier flag; deriving both from `idle_for` fixed that by construction.
  Evidence: `.mj/agents/f456261d36865e2f0186935ab15b407f/c3-report.md`, test `known_defect_wake_cap_race`.
- Observation: the leased snapshot the park sees (`ManagedSessionSnapshot`, `mj-core/src/state.rs` around line 632) does not carry the worker's per-command record `RelaySnapshot.handled_commands`; only `materialized.last_turn_outcome` and the current turn and queue reach the controller.
- Observation: in the Move model, `LifecycleRequest::ChildHandback` means the child's Park lifecycle operation (`mj-daemon/src/daemon/lifecycle.rs` around line 110 maps `LifecycleKind::Park` to it), not handback settlement.


## Decision Log

- Decision: split the work into three models, one per group of facts, rather than one combined model.
  Rationale: the catalogue groups 81 defects by the fact whose ownership was wrong. Worker ownership and startup outcome (groups G2 and G7, 24 defects), report and receipt (G3 and the "answered" half of G1, about 20), and borrowers and idleness (G6 and the "idle" half of G1, about 12) touch mostly disjoint production code and disjoint durable state. One model with all of them would be too large to check in seconds. The models meet at narrow points: the handback model emits `Park` as an effect that the park model consumes, and the park model treats the idle lease as an oracle whose verdict the borrow model owns.
  Date/Author: 2026-12-07, parent.
- Decision: leave close and cascade ordering against the parent's checkpoint (catalogue G5-1 to G5-3, G5-12) to Move V2, close kind (G5-16) to Move V3, and relay barrier internals to the relay plan. Integration faults (G2-12, G2-14, G2-15, G5-7, G5-15) stay with integration tests.
  Rationale: `.agents/plans/model-checked-move.md` Milestone V2 (landed) models the source cut and the stopping of children before it, and V3 (in progress in another session) owns close kind and the submission fence. Modelling them twice would create two owners of the same rule. The child-selection rows G5-8 to G5-11 (which children a cascade stops) are child-specific; decide after C3 whether they need a milestone.
  Date/Author: 2026-12-07, parent.
- Decision: extraction commits do not change behaviour. When a model reproduces a defect, the milestone first adds a known-defect test. If the fix is local and leaves the code simpler (one owner, one transaction, one predicate), the milestone fixes it in a separate commit and the known-defect test becomes an ordinary property. If the fix needs a design choice this plan does not make, the known-defect test stays, the issue is filed or updated at that moment, and the milestone stops there for that defect.
  Rationale: this is the pattern that worked for the mailbox (`M1b`) and keeps reviews of the extraction separate from reviews of behaviour changes. `AGENTS.md` requires fixing legitimate bugs when the design is sound, and the user's standing rule is that every deferred defect gets an issue at decision time.
  Date/Author: 2026-12-07, parent.
- Decision: #1744 item 1 (foreground lifecycles cancel a committed worker replacement) and item 2 (project-memory writes between the last sync and the park) are known-defect tests in C1, not fixes.
  Rationale: item 1's obvious fix (wait for the swap) conflicts with the rule that daemon handoff waits take seconds, because a worker reconnect may take up to 300 s (`WORKER_RESTART_TIMEOUT`); the issue says it needs either a durable waiting operation or a swap whose admission-held phase is bounded separately. Item 2 needs a worker-side write barrier. Both are design changes beyond this plan. #1744 item 3 (startup rejection stops a child that already did the work) is in scope for C1b, because the worker's own journal at the idle barrier already says whether the brief was accepted (`lease.reserved_snapshot()`).
  Date/Author: 2026-12-07, parent.
- Decision: in the park model, a wake that fails across a daemon crash may end either with the child `Parked` and the failure recorded, or with the child `Running` and the session actor's dead-worker recovery restarting its worker. Both count as settled.
  Rationale: today a live daemon rolls back to `Parked`, and a restarted daemon lets the actor restart the worker. Either way the pending input is delivered or definitely refused, which is what the parent needs. Forcing one outcome would add recovery code without a user-visible benefit. If the model shows that one of the two paths loses input, revisit.
  Date/Author: 2026-12-07, parent.
- Decision: in C2, route the settlement transaction's already-accepted outbox insert through `delivery_machine::apply_row` instead of raw SQL.
  Rationale: `AGENTS.md` asks for one owner per fact; the outbox row's state already has an owner in `mj-core/src/mailbox/delivery_machine.rs`, and a second writer is the pattern behind several past mailbox defects.
  Date/Author: 2026-12-07, parent.
- Decision (2026-12-07, supersedes the C2 property "at most one outbox row per finish identity, plain or correction, never both"): a plain report and its correction may both exist for one finish identity. The property is at most one row per key, with coexistence only after the plain report reached the parent and unanswered parent messages remained, plus a separate property that unanswered messages are never dropped. Where the existing settlement skips a correction because a plain row already exists, the model keeps today's behaviour and, if that loses the correction, records it as a known defect.
  Rationale: the C2 implementer pointed out that catalogue row G3-8 (`af2aa9f25`, `53bd4b283`) deliberately sends a correction with its own key after a plain report delivered by peer, so the earlier wording contradicted intended behaviour. What matters to the parent is that each key is delivered once and no unanswered message is lost.
  Date/Author: 2026-12-07, parent.
- Decision (2026-12-07, after C1): move `subagent_status`, `finish_identity` and the state-derivation part of `InputProgress::status` from the daemon into `mj-core`, so the C2 model runs the real status projection; done mechanically in C2 commit `626c3cf6a`.
  Rationale: catalogue rows G1-1, G1-2, G4-1 to G4-3 are defects in that projection; a model that treated it as an opaque input could not express them.
  Date/Author: 2026-12-07, parent.
- Decision (2026-12-07, after C1 review): the housekeeping park admission must take no resource before the decision that needs it: gate first, then the durable intent read, then the project-memory slot, then handoff admission, each only if the earlier ones passed. C1's extraction had evaluated all four before deciding.
  Rationale: `AGENTS.md` requires acquiring resources after the decision. Holding the memory slot during a park that defers anyway can make a turn-end memory sync find it busy, which widens the gap in #1744 item 2.
  Date/Author: 2026-12-07, parent.
- Decision (2026-12-07, after C1): C1b fixes #1744 item 3 and makes the Park refuse cancellation (preferably `lifecycle_starts_committed(Park) = true`), and drops the unused `unpark_running` parameter and `Waking` from the production `ChildLife` API. It does not merge the two park writes into one transaction. The mailbox delivery change in C1's extraction (a park in flight counts as parked) is kept.
  Rationale: refusing cancellation makes the contract match what already happens (the close waits for the Park), and honouring it would add cancellation plumbing for a delay of at most `PARK_TIMEOUT`. The two-transaction write has no reachable bad state, so merging it is not worth the review cost now. The mailbox change aligns that site with the `send_input` predicate, which is the purpose of the single `ChildLife` predicate.
  Date/Author: 2026-12-07, parent.
- Decision (2026-12-07): #1807 (woken child never re-parked) is fixed after C2 lands, on top of C2's extracted coordinator decisions, preferably by removing the coordinator's in-memory `noticed` copy in favour of the durable `noticed_turn`.
  Rationale: the coordinator is in `mj-daemon/src/daemon/delegation.rs`, which C2 is extracting; a fix now would conflict with C2 and add a third owner of "has this turn been settled" instead of removing one.
  Date/Author: 2026-12-07, parent.
- Decision (2026-12-07): the #1744 item 3 check finds the brief's receipt from the live leased snapshot's last turn outcome first; otherwise, if the daemon's projection has caught up with the leased snapshot's applied event ordinal, from `load_prompt_acceptance`; if the projection is behind, the stop returns `Busy`. No relay protocol change.
  Rationale: the worker's per-command record does not reach the controller, and publishing it would be a protocol change with compatibility work for a narrow case. A `Busy` failed-start stop already makes the startup drain fall back to observing the brief through the projection, so refusing when the projection lags neither loops nor guesses.
  Date/Author: 2026-12-07, parent.
- Decision (2026-12-07): `write_workspace_file` fencing only its own session is intended, not a defect; C3 removes that known-defect test.
  Rationale: the upload's lease protects the target session's own turn from a file appearing mid-turn. Sibling borrowers see an upload like any other concurrent edit, and fencing the whole checkout would refuse uploads whenever any sibling works.
  Date/Author: 2026-12-07, parent.
- Decision (2026-12-07): the wake cap race is fixed in C1b by checking the cap inside `begin_subagent_unpark`'s write from committed state, as registration does, and dropping the pre-check in `unpark_child`. If a stopped borrower's resume during suspend-blocker repair is reachable, the resume takes the registration gate's read side rather than being refused outright.
  Rationale: one serialized decision replaces checks on two snapshots; a resumed borrower attaches to the checkout just as a new registration does, and refusing borrower resumes would leave the user stuck.
  Date/Author: 2026-12-07, parent.
- Decision (2026-12-07, supersedes the Plan of Work instruction "make the caller take one snapshot" for `stop_borrowed_workers`): in `stop_borrowed_workers`, liveness probes run on the in-memory view as an observation only; one durable view loaded after the probes decides both the stop set and the parent's notice, with liveness looked up from the probes and defaulting to unknown.
  Rationale: C3 merged the two reads into one taken before the probes. Review round 1 found that a child registered during the probes was stopped but left out of the notice, and round 2 found that a child that stopped on its own during the probes was recorded and stopped again. Both came from a stale view deciding membership. The original code's post-probe load was the right owner; the defect was only that nothing said so.
  Date/Author: 2026-12-07, parent.
- Decision: in C3, introduce one idle verdict `idle_for(facts, context, now_ms) -> IdleVerdict` in `mj-core/src/activity.rs`, and derive both `safe_to_replace_for` and `replacement_blockers` from it. The caller passes the instant; the function does not read the clock.
  Rationale: removes the hand-maintained twin and makes the predicate pure so the model can use it. The relay plan's R2 already passes a single instant into its retry gate for the same reason.
  Date/Author: 2026-12-07, parent.
- Decision: run C1, C2 and C3 in parallel, each in its own detached-HEAD worktree under `.mj/worktrees/`, each with one implementer who is the only builder in that worktree. The parent merges each milestone into `master` by commit ID.
  Rationale: the production code each milestone changes is mostly disjoint (see Plan of Work for the shared files and who owns them). Detached worktrees avoid creating branches, which `AGENTS.md` forbids without an explicit instruction.
  Date/Author: 2026-12-07, parent.


## Outcomes & Retrospective

Nothing yet.


## Context and Orientation

This section explains the parts of Mjolnir the plan touches, for a reader who has only this repository.

The daemon (`mj daemon-run`, crates `mj-daemon` over `mj-controller`) is the control plane. It owns the SQLite store (crate `mj-store`), session records, lifecycle operations, and the HTTP API. A worker (crate `mj-worker`, Cargo package `brokk-mj-worker-runtime`) runs one session's coding agent ("harness") and keeps a relay journal of commands and events in its own SQLite file. Workers keep running when the daemon restarts; the next daemon reattaches. The session actor (crate `mj-session-runtime`, `src/session_manager/actor.rs`) is the daemon's per-session task that holds the connection to the worker and keeps a synced copy of the worker's state ("snapshot").

A sub-agent, or child, is a session started by another session, its parent, through Mjolnir's delegation tools. The relation is stored in `subagent_sessions`. A plain worker child usually borrows its parent's environment: its `environment_bindings` row points at the parent's container and checkout, so it runs as a separate worker process inside the parent's container and edits the parent's files. Such a child is a borrower; the parent is its workspace owner (`State::workspace_owner` in `mj-core/src/state.rs` around line 3277, `State::active_borrowers` around line 3143).

When a child finishes, it calls the handback tool with its result. The worker records the handback in its journal (local route) or the daemon records it in SQLite (daemon route). The child's finish report reaches the parent as a mailbox event, either directly from the child's worker to the parent's worker over a peer socket (with a `LocalFinishReceipt` journaled on acceptance) or through the daemon's `mailbox_outbox` table. The daemon's record that "the parent has been told about this finish" is the `reported_finish` field in the child's `subagent_sessions.record_json`, written in the same transaction as the outbox row (`enqueue_subagent_reports_with_locally_reported`, `mj-store/src/database/delegation.rs` around line 415). The daemon decides what to do with a finished child in `settle_child` (`mj-daemon/src/daemon/delegation.rs` around line 975): remind it to hand back, wait for its review, mark the turn noticed, enqueue the report, and finally park it.

To park a child means to stop its worker process while keeping its record, journal and checkout, so it costs nothing while idle. The record's state becomes `Parked`. Parking is done by the daemon's housekeeping path (`mj-daemon/src/daemon/subagent_park.rs`, `stop_idle_subagent`, and `mj-controller/src/controller/subagent_park.rs`, `stop_idle_subagent_worker`), admitted in `mj-daemon/src/daemon/lifecycle.rs` (`admit_lifecycle_mode` with `AdmissionMode::HousekeepingPark`, decision checks around lines 344 to 360 and 696 to 760). To unpark means to start the worker again when the parent sends the child a message or input (`unpark_subagent` in both `subagent_park.rs` files; the commit point is `begin_subagent_unpark` in `mj-store/src/database/worker_restart.rs` around line 19, which in one transaction inserts a worker restart intent and changes the record from `Parked` to `Running`). A worker restart intent is a durable row in `worker_restart_intents` that says a worker boot is in progress, with phases `Prepared`, `Swapping` and `AwaitingReadiness`; its decisions are in `mj-core/src/state/worker_restart_machine.rs`.

When a child's first prompt (its brief) is refused at startup, the daemon stops it and records it as a failed start (`reject_startup` in `mj-daemon/src/daemon/state.rs` around line 2308, then `fail_subagent_start` in `mj-daemon/src/daemon/subagent_park.rs` around line 165, which runs a non-housekeeping Park with a failure cause and records `Error`).

Several admission mechanisms decide who may act on a session. The recovery gate (`mj-core/src/recovery_gate.rs`) gives one foreground holder or several background holders per session; a foreground entry can preempt background work, including a worker replacement. The lifecycle registry (`owner().lifecycle` in daemon memory) records which lifecycle operation (Park, Unpark, Suspend, Restart, Move, and so on) is running for a session, and `admit` in `mj-core/src/state/move_machine.rs` (around line 585) decides whether a new request joins, waits, is refused, or preempts it. Daemon handoff admission (`activity` and `activity_unless_draining` in `mj-controller`) is what a daemon upgrade waits for; while a handoff drains, deferrable work is refused. These must be held only for short, bounded steps.

An idle workspace lease (`IdleWorkspaceLease` in `mj-controller/src/controller/checkpoint/workspace_lease.rs`) is how the daemon makes sure a worker is idle and stays idle while it does something that needs that: it takes the actor's connection exclusively, asks the worker for an idle barrier (`ReserveIdle`, or the older `BeginCheckpoint`), and holds it until it drops the connection. The verdict "is this worker idle?" comes from `safe_to_replace_for` in `mj-core/src/activity.rs` (around line 708). Nothing about a lease is durable. Borrower registration (`start_subagent_session` in `mj-daemon/src/daemon/create.rs` around line 395, durable commit `register_subagent_with_startup_admitted` in `mj-store/src/database/sessions.rs` around line 235) and suspend-blocker repair (`resolve_suspend_blockers` in `mj-daemon/src/daemon/close.rs` around line 160) exclude each other through an in-memory read-write lock per workspace owner (`borrower_registration_gate`, `mj-daemon/src/daemon/state.rs` around line 299).

Stateright is a model-checking library for Rust (workspace dependency `stateright = "0.31"`, a dev-dependency of `mj-core`). A model implements `stateright::Model`: a `State` type (must be `Clone + Debug + Hash`), an `Action` type, `init_states`, `actions(&state, &mut Vec<Action>)`, `next_state(&state, action) -> Option<State>` and `properties()`. Properties are `Property::always(name, fn)` for safety and `Property::sometimes(name, fn)` as reachability witnesses that keep a property from passing vacuously; the condition is a plain function pointer `fn(&Model, &State) -> bool`, so configuration (such as which mutant is active) lives on the model struct. A test runs `model.checker().spawn_bfs().join()` then `assert_properties()`. A mutant test asserts the checker finds a counterexample with `assert_any_discovery("property_name")`, which returns and prints the path; do not use `assert_discovery`, which pins one exact path. Use single-thread breadth-first search for shortest, deterministic counterexamples.

Liveness ("eventually") is checked without Stateright's `eventually`, in two parts, using `mj-core/src/model_check.rs`. First, every environment action that can recur (crash, lost reply, duplicate, hold, retry tick, concurrent request) spends a fault budget: a counter in the model's state that limits how many times that fault may be injected in one run. Resolving a fault (ending an outage, clearing a hold) is free and always enabled, so a protocol that is correctly waiting can always finish. No action that leaves the state unchanged is ever enabled. Then `model_check::assert_acyclic(&model)` proves no reachable state reaches itself, so any cycle is the protocol's own livelock. Second, `Property::always("<name>_settled", |m, s| !model_check::is_terminal(m, s) || settled(s))` proves every final state is settled. Together they mean that with a bounded number of faults, every run ends settled. Small budgets (usually one or two per fault) keep each default model test under five seconds; deeper budgets go in separate `#[ignore]` tests.

The existing models to copy from are `mj-core/src/state/move_machine.rs` with `move_machine/model.rs` (three pure layers `step`, `recover` and `admit`; the model keeps durable `store` state separate from volatile `world` state so a crash can drop the world and keep the store), `mj-core/src/state/worker_restart_machine.rs` with `model.rs` (a `Mutant` enum on the model, bounded `crash_used`), and `mj-core/src/mailbox/delivery_machine.rs` (a row-level `apply_row` that the store calls inside its write transaction, plus a scheduling `step`). `.agents/docs/subagent-lifecycle/` holds the three reconnaissance reports this plan is built on: `park-protocol-map.md`, `lease-handback-map.md` and `defect-catalogue.md`. They give line-level detail for every decision point named below; treat their line numbers as approximate and re-read the code before editing.


## Plan of Work

Each milestone follows the same shape. First, create a pure module in `mj-core` whose functions make the milestone's decisions, and change production code to call them, without changing behaviour. Run the affected crates' existing tests to show behaviour did not change. Second, write a Stateright model in a `model.rs` submodule that composes those functions with an environment of faults, and the properties listed for the milestone. Third, add one mutant per catalogued defect that can be expressed as a change to a pure decision, and a known-defect test for each open or suspected defect the model reproduces. Fourth, for each reproduced defect, either fix it in its own commit (when local and simplifying) or record it as described in the Decision Log.

Where a decision is made by several predicates today, the milestone replaces all of them with the one pure function, even at sites outside its main files; that is the point of the work. Where the reconnaissance reports a fact decided from two snapshots, find which read owns the fact and make every other read an observation that cannot change it. Do not simply merge the reads into one: in `stop_borrowed_workers`, the liveness probes take time, and the durable view loaded after them must decide which children are stopped and named (see the Decision Log entry of 2026-12-07 that supersedes the "one snapshot" instruction).

Shared files and ownership while milestones run in parallel: `mj-daemon/src/server_runtime/api.rs` is edited by all three, in different functions (C1 owns `unpark_child` and the parked predicate in `wait`/`list_agents` output; C2 owns `reconcile_children`, `remind_subagent_to_hand_back`, `park_waits_for_parent_turn` and `report_turn_ended`; C3 owns `write_workspace_file`). `ensure_subagent_slot_available` (the live-children cap) belongs to C3; C1 models unpark's cap check as an input it does not change. `IdleWorkspaceLease` belongs to C3; C1 treats the lease as an oracle that returns the worker's facts at the barrier or refuses. `mj-daemon/src/daemon/mailbox_delivery.rs` and `mj-core/src/mailbox/delivery_machine.rs` are also being changed by Move V3 (#1752) in another session; before editing either, fetch `origin/master`, check `git log origin/master -- <file>` for new commits, and merge first. The same applies to `mj-daemon/src/daemon/lifecycle.rs`, which the Move work edits often.


### Milestone C1: park and unpark ownership

Scope: who owns a child's worker from the end of its turn until it is parked, woken again, or stopped as a failed start. This covers catalogue group G2 (14 defects), G7 (10), the park-related rows of G1 and G4, and #1744.

Create `mj-core/src/state/child_park_machine.rs`, declared from `mj-core/src/state.rs` next to `move_machine` and `worker_restart_machine`, with these pure functions. Names may be refined; record any change in the Decision Log.

`ChildLife::of(state, park_running, unpark_running) -> ChildLife` returns one of `Running`, `Parking`, `Parked`, `Waking`, `Closing` or `Other`. It replaces the separate "is this child parked or parking?" checks in `mj-daemon/src/server_runtime/api/subagent_input.rs` (around lines 765 and 901), `unpark_child` in `api.rs` (around line 2441), `mailbox_delivery.rs` (around line 607), `RuntimeState::unpark_subagent` in `mj-daemon/src/daemon/subagent_park.rs` (around line 327) and the `parked` field of `list_agents` (around line 2679 in `api.rs`).

`park_admission(input) -> ParkAdmission` returns `Admit`, `Defer(reason)` or `Refuse(reason)`. Its input is assembled once under the runtime owner lock: whether a lifecycle intent is queued for the session, whether a person's intent is queued, the registry's running lifecycle and retained result, the recovery gate's answer to `try_enter_foreground`, whether a durable worker restart intent exists, whether the project-memory sync slot is free, and whether handoff is draining. It replaces the checks in `admit_lifecycle_mode` for `AdmissionMode::HousekeepingPark` (`lifecycle.rs` around lines 344 to 360 and 696 to 760). The SQLite intent read stays under the owner lock, as #1744's comment requires until item 1 is fixed.

`park_decision(input) -> ParkDecision` returns `Stop`, `Busy(reason)` (with distinct reasons: declined by admission, worker busy at the barrier, undelivered mail), `NotRunning`, or, for a startup-failure stop, `BriefAccepted(ordinal)`. Its input is the durable record state, whether a close is requested, whether undelivered child mail exists (`child_has_undelivered_mail`), the worker's facts at the idle barrier (or `None` if the lease was refused), and, for a startup failure, the brief's command identity. It replaces the inline checks in `stop_idle_subagent` (`mj-daemon/src/daemon/subagent_park.rs` around lines 238 to 255) and `stop_idle_subagent_worker` (`mj-controller/src/controller/subagent_park.rs` around lines 200 to 257). In the extraction commit, `BriefAccepted` is never returned, because production does not make that check today; C1b adds it.

`unpark_decision(state, intent, liveness) -> UnparkDecision` returns `AlreadyRunning`, `RetireDeadIntent`, `RefuseLiveBoot`, `Begin` or `Refuse(state)`. It replaces the checks at the start of `unpark_subagent_worker` (`mj-controller/src/controller/subagent_park.rs` around lines 598 to 626). Liveness has three values, `Alive`, `Dead` and `Unknown`; unknown never counts as dead (catalogue G2-8).

`wake_failure(liveness, working_directory_missing) -> WakeFailure` returns `RollbackToParked`, `MarkError` or `LeaveForActor`, replacing the error path of `unpark_subagent_worker` (around lines 710 to 775).

`startup_rejection(group_phase, record_state, worker_facts_at_barrier) -> StartupRejection` decides what `fail_subagent_start` does: already stopped, stop with cause, or (after C1b) brief accepted instead. It replaces the decision in `fail_subagent_start` (`mj-daemon/src/daemon/subagent_park.rs` around lines 165 to 224) and the `startup_worker_stopped` / `startup_worker_is_terminal` predicates.

Call `admit`, `lifecycle_preempts` and `preemption_cancels_owner` from `move_machine.rs` and the boot phases and `recovery` from `worker_restart_machine.rs` rather than copying them. An unpark is a worker restart boot plus the `Parked` to `Running` change in the same transaction.

The model, in `mj-core/src/state/child_park_machine/model.rs`, has a durable store (record state, native session ID, worker restart intent and phase, whether undelivered child mail exists, startup group phase, close requested durably) and a volatile world (worker `Alive`, `Dead` or `Unknown`; whether the worker has an active turn, a queued prompt, or has accepted and completed the brief; the registry's running lifecycle; the recovery gate's holders including a worker replacement; the in-memory close request; whether handoff is draining; whether the daemon is up). Environment actions, each with a budget where it can recur: the coordinator requests a park; each park step (admission, lease, stop worker, write native ID, write `Parked`, release); input arrives from `send_input` or mail and drives each unpark step (decision, prepare, commit, start worker, ready or fail); the worker accepts or completes its brief; startup is rejected; a person closes or destroys the child; a worker replacement starts and commits; a foreground lifecycle preempts background work; daemon crash between any two durable writes; worker crash at any time; a lost reply from the idle reservation, the worker stop or the wake; handoff starts draining.

C1 properties, in plain words. A stopped worker never has a `Running` record once the daemon is quiescent, and a `Parked` record never has a live worker. A park or startup-failure stop never stops a worker that holds an accepted but unfinished prompt, a queued prompt, or undelivered mail for the child. A child whose brief was accepted and completed is never recorded as a failed start (known defect, #1744 item 3, until C1b). A `Parked` record never has a worker restart intent row, and an intent implies the record is `Running` or owned by another lifecycle. Two operations never own one child's worker at the same time. Input submitted during a park is either delivered to a live worker afterwards or definitely refused so the sender can resubmit with the same identity; it is never silently dropped or applied twice. Handoff admission is never held across worker preparation or readiness waits. Destroying or closing a parked child never starts its worker. A `Parked` write never overwrites a newer `Closing` or `Destroying` state written by another owner. Liveness: a finished, informed, idle child with no pending input ends `Parked` or with its deferral reason ended; an accepted wake ends with a ready worker or with the child `Parked` and the failure recorded, or `Running` under the actor's recovery (see the Decision Log); a startup rejection with no accepted brief ends with the worker stopped, the group failed and the parent told.

C1 mutants, one per catalogued defect (fixing commit in brackets): housekeeping park preempts a worker owner instead of deferring [6d36ecf2c]; deferred admission applied to the startup-failure park [594ffba6f]; park keeps admission or the memory slot while handoff drains [a69665ce7]; a declined park discards the retained Restart owner [4ab96beb2]; unknown liveness read as dead, and failed-wake rollback not atomic with releasing the intent [d18c13c80, 427171943]; `Running` and the boot intent not published together, or an observation timeout stops a live worker [5f246a135]; an accepted wake retried without backoff (expect a cycle) [6a662bf71]; an owner writes `Parked` after releasing admission [85b7869b5]; park intent not durable before the stop, or a settlement settles another park [406d3add2, 229120800, f903b95c7, a2a2f2888]; re-parking a child that `send_input` is starting [1319afce6]; a refused first prompt leaves a live idle child [ba6c34276]; failure published on `Busy` or `Error` recorded before the stop is confirmed [88c36a368 and its follow-ups through f952ffd12]; received readiness lost to an uncommitted expiry [f7a43a61c]. The catalogue rows G2-1 to G2-13 and G7-1 to G7-10 give the triggering order and the property for each. Where a defect cannot be expressed as a change around the pure functions, record that in `Surprises & Discoveries` and keep only the property.

C1 known-defect tests: #1744 item 1 (a foreground lifecycle cancels a committed worker replacement, leaving a boot intent with no in-process owner while operations see no socket); #1744 item 2 (a background task writes project memory after the last sync and before the worker stops; model it as an abstract "unsynced write" event); #1744 item 3. Also add a known-defect test for each suspected defect from `Surprises & Discoveries` that the model reproduces (the ignored Park cancel, the two-transaction park write, post-commit unpark preemption, the stale-clone `Parked` write). If the model shows a suspected defect cannot happen, record why in `Surprises & Discoveries`.

Acceptance: `cargo test -p brokk-mj-core child_park_machine` passes with every base property, every mutant caught, and every known-defect test showing its counterexample; each default model test under five seconds. The affected suites still pass: `cargo test -p brokk-mj-daemon subagent_park`, `cargo test -p brokk-mj-daemon subagent_input`, `cargo test -p brokk-mj-daemon delegation`, `cargo test -p brokk-mj-controller subagent_park`, `cargo test -p brokk-mj-store worker_restart` (check the exact package names in each crate's `Cargo.toml`; report the test count for each filter, because a filter that matches nothing still reports success). Strict clippy passes on the changed crates.


### Milestone C1b: fix what C1 confirms

For each defect C1's model reproduces, decide by the rule in the Decision Log. These are expected to be local and in scope:

#1744 item 3. Make the startup-failure stop check, under the idle barrier, whether the worker's journal at the barrier (`lease.reserved_snapshot()`, fields `materialized.last_turn_outcome`, `active_turn`, `queued_prompts` and the handled-command record) shows the brief accepted; if so, return `BriefAccepted(ordinal)` and resume the acceptance path instead of stopping. The brief's command ID is `startup_step_id(group_id, "prompt")` (`mj-store/src/database/startup.rs` around line 726). Two earlier attempts were reverted (`0132c77e8` reverted by `d7cde95e0`, and `b350ab3bf` reverted by `83bc80b43`); read both and their surrounding history (`gh issue view 1738`, `gh issue view 1744`, and `mj-memory` `search_history` for the commit IDs) and record in the Decision Log why this attempt avoids what made them fail.

If the model confirms them: make the park write the native session ID and the `Parked` state in one transaction, and write only the fields Park owns rather than a whole clone from the start of the park; and decide what the person's close does to a running Park (honour the cancel before the worker stop, or keep waiting) and make the code say so in one place.

Acceptance: each fixed defect's known-defect test is now an ordinary property and passes; the mutant that reintroduces it is caught; the affected suites still pass. Each fix is its own commit, and its body says which ownership change makes the race impossible, as `AGENTS.md` requires.


### Milestone C2: handback settlement

Scope: whether a finished child's result has been recorded once and told to the parent once, and when the child may be parked. Catalogue group G3 (14 defects), the "answered" rows of G1 (G1-1 to G1-7), and G4-1 to G4-5.

Create `mj-core/src/state/handback_machine.rs` with a worker half and a daemon half.

Worker half: `local_finish_decision(facts) -> LocalFinish`, returning `Report { source }` or `DeferToDaemon(reason)`, replacing the inline conditions in `reportable_local_finish` (`mj-worker/src/relay/reporting.rs` around line 313); `record_local_handback(journal, request, review_open)`, folding the decisions of `RecordLocalHandback` (journal dedup by carried turn, clearing the quota retry deadline, removing queued quota retries for the answered turn) currently in `mj-core/src/relay/snapshot/commands.rs` around line 559 and `mj-worker/src/relay/commands.rs` around line 2198; and `peer_finish_step(state, outcome)`, which journals a `LocalFinishReceipt` only after the parent accepted, replacing the decision in `spawn_local_finish` (`mj-worker/src/worker_runtime/subagents.rs` around line 2100) and `submit_peer_mailbox_with_commit` (`peer_client.rs` around lines 300 to 412).

Daemon half: `settle_child_step(image) -> Vec<ChildEffect>`, replacing the decision cascade in `settle_child` (`mj-daemon/src/daemon/delegation.rs` around lines 975 to 1163) and the dispositions in `reconcile_children` (`api.rs` around lines 3090 to 3147), with effects `Remind`, `HoldFollowUp`, `RecordReminderFailed`, `MarkNoticed`, `EnqueueReport`, `Wait(reason)`, `RetryPark`, `ParkAfterParentTurn`, `Park` and `Settled`; `settlement_plan(image, identity) -> SettlementPlan`, returning `Skip(reason)`, `InsertAccepted { ordinal }` or `InsertPending { key }`, replacing the body of `enqueue_subagent_reports_with_locally_reported` (`mj-store/src/database/delegation.rs` around line 415); and `recover(durable)`, saying what the next daemon owes each child (reminder, noticed marker, report, park retry). Keep `report_state`, `has_handed_back`, `subagent_status` and `finish_identity`, which are already pure, as inputs. Route the already-accepted outbox insert through `delivery_machine::apply_row` (see the Decision Log).

The model composes the handback machine with `delivery_machine`'s row decisions for the outbox. Its store holds the child's handback rows, `noticed_turn` and `reported_finish`, the outbox rows for the plain and correction keys, and the parent's accepted ordinal; its world holds the child worker's journal (recorded handbacks, local finish receipts, both as bounded windows), the review state (open, closed, unknown), whether a handback is queued in the daemon, the parent's turn state, and the peer socket. Environment actions: the child hands back (on either route, including a retry with a new request ID after the review closes), the child's turn ends, the peer submit is accepted, refused, or its acknowledgement is lost; the daemon reconciles; the parent accepts or the outbox delivers; the review opens or closes; daemon crash between `mark_subagent_turn_noticed` and the settlement transaction, and between the outbox insert and delivery; worker crash between the parent's acceptance and journaling the receipt.

C2 properties: at most one handback text per child turn is used as the report, across routes and restarts; for each finish identity there is at most one outbox row per key (plain and correction), and the two may coexist only when the plain report reached the parent (by peer receipt or an accepted plain row) and unanswered parent messages remained; `reported_finish` covers an identity exactly when it has a row under either key or a settled confirmed peer receipt, and the marker and row commit together; if unanswered parent messages remain when an identity is settled, the parent is eventually told about them, by a correction or by a plain report that carries them; `reported_finish` and `noticed_turn` never decrease; the parent's journal delivers a given finish key at most once; a child is parked only after `reported_finish` covers its last completed turn (or the ending is not news) and, if its processes are alive, after the parent turn that received the report ended; a local finish never reports a turn the daemon should judge; a receipt with an accepted ordinal exists only if the parent accepted that key; a failed delivery to a child changes facts about the message, never the child's recorded state. Liveness: every finished plain child is eventually told or declared not news (this is the property #1803, a report delivered 11 hours late with an unknown cause, would violate); every awaiting-handback, awaiting-review or held state resolves after a daemon crash.

C2 mutants, from catalogue rows G1-1 to G1-7, G3-1 to G3-13 and G4-1 to G4-5 (fixing commits a91cfd04c, 62344ff4a, e12070555, 4d3c86a58, 49474bbca, e4639b18a, 9130f139e, a805cc5dd, de3550835, 8acaaaf3f, 502f78703, e83b35ea8, 0a5cc1ee6, af2aa9f25 and 53bd4b283, 761c0d443, 65ac0306d, 698dc8d81, d0648995d, 70bf11c36, 60adf13fe, f8441e08c, 8308bd0c1, d1fb3e2ca), plus 918e65366 (local finish admission not held through delivery and receipt) and two pinning mutants from the lease-handback map: marker and outbox row written in separate transactions, and `mark_subagent_turn_noticed` reading outside the serialized writer. Known-defect tests if the model reproduces them: a daemon-route handback followed by a local retry with a new request ID leaving two different reports for one turn; a lost peer acknowledgement whose daemon re-enqueue reaches the parent twice after the key leaves the parent's retention window (`RELAY_RETRY_ID_RETENTION`).

Acceptance: `cargo test -p brokk-mj-core handback_machine` passes as for C1; the affected suites pass: `cargo test -p brokk-mj-daemon delegation`, `cargo test -p brokk-mj-store delegation`, `cargo test -p brokk-mj-store mailbox`, `cargo test -p brokk-mj-worker-runtime handback`, `cargo test -p brokk-mj-worker-runtime reporting`, `cargo test -p brokk-mj-core mailbox::delivery_machine` (with counts). Strict clippy on the changed crates.


### Milestone C3: borrowers, idle leases and one idle verdict

Scope: who may attach to or edit a shared checkout, and the single answer to "is this worker idle?". Catalogue group G6 (8 defects) and G1-8, G1-9.

In `mj-core/src/activity.rs`, add `idle_for(facts, context, now_ms) -> IdleVerdict`, where `IdleVerdict` is `Idle` or `Busy(BusyReason)` and the context names the harness, the replacement kind, whether queued prompts are tolerated, active monitors, reviewer admissions, review open, and the caller's own barrier. Make `safe_to_replace_for` and `replacement_blockers` thin wrappers over it, and thread `now_ms` from callers instead of reading the clock inside `quiet_at`. Replace the evaluation sites listed in the lease-handback map, section 2.2: the actor's lease pre-check (`mj-session-runtime/src/session_manager/actor.rs` around line 2158), the controller checks in `workspace_lease.rs` (`reserve_connection_for_upgrade`, `verify_reserved_snapshot`, `acquire`, `verify`), the worker's `ReserveIdle` handler (`mj-worker/src/relay/requests.rs` around line 870), the suspend-busy fallback (around line 1183) and the daemon's advisory policy (`mj-daemon/src/daemon/snapshot.rs` around line 424). The difference in queued-prompt treatment between the two lease flavours becomes an explicit field of the context; do not change which flavour tolerates queued prompts in this milestone.

Create `mj-core/src/state/borrow_machine.rs` with `admit_registration(durable, gate) -> Result<(), Refusal>` (one decision for "may a new borrower attach?", replacing the separate checks in `register_subagent_inner`, the `admit` closure of `register_subagent_with_startup_admitted`, and the registration gate), `borrowers_to_fence(durable) -> Vec<(SessionId, FenceKind)>` (replacing `active_borrowers` plus the per-state match in `acquire_suspend_blocker_lease`, `close.rs` around line 25), and `slot_available(durable, kind)` (the live-children cap, replacing the three callers of `ensure_subagent_slot_available` that each read a different snapshot). The cap check should happen in the same serialized decision as the write that consumes the slot; if that needs a production change beyond extraction, it is a C3 fix commit under the Decision Log rule.

The model's store holds the workspace owner's environment phase, the parent's state, and the borrowers with their states and kinds; its world holds the registration gate, each session's recovery gate holder, each session's lease (none, acquiring, reserved, released, lost), and each worker's activity. Environment actions: a borrower registers; suspend-blocker repair runs (enumerate, fence, edit, release); a borrower is unparked or a stopped borrower resumes; a file is uploaded through `write_workspace_file`; a prompt arrives at a borrower directly; worker crash with a barrier held; daemon crash during repair; lost reply to `ReserveIdle` or `ReleaseCheckpoint`; handoff drains.

C3 properties: no borrower enters the set a running repair enumerated, and no repair edit starts while a registration holds the gate; while the checkout is edited, every active borrower and the parent are leased or parked with their foreground admission held, and none has a running turn; at most one lease per session, a lease implies held admission; no durable state says a lease is held after any crash; live workers per workspace owner never exceed the cap, including concurrent registrations and wakes; `safe_to_replace_for`, `replacement_blockers` and the worker's `ReserveIdle` agree for the same inputs (true by construction once `idle_for` exists; keep one model property that checks it). Liveness: every lease is released on every exit path; every registration either commits with its first prompt or leaves nothing.

C3 mutants, from catalogue rows G6-1 to G6-7, G1-8 and G1-9 (fixing commits 3cd915963, 7a6b0eb91 and edc556e73, ca6fa2a7f, b398b2d6a, 95d83357d, b9f1bc780 and 5f3819791, 808f22e85, 8043956a3, b8d19a95f), plus 70fd2d39c (confirming an accepted legacy barrier with its own command shape). Known-defect tests if reproduced: the file-upload sibling gap, the cap race between concurrent wakes, and a stopped borrower resumed during repair without the registration gate.

Acceptance: `cargo test -p brokk-mj-core borrow_machine` and `cargo test -p brokk-mj-core activity` pass as for C1; affected suites: `cargo test -p brokk-mj-controller workspace_lease`, `cargo test -p brokk-mj-daemon close`, `cargo test -p brokk-mj-daemon create`, `cargo test -p brokk-mj-store sessions`, `cargo test -p brokk-mj-worker-runtime requests`, `cargo test -p brokk-mj-session-runtime actor` (with counts). Strict clippy on the changed crates.


### Decision point after C3

Look at catalogue rows G5-8 to G5-11 (a cascade stops the right children: skips already-stopped ones, waits for ones already stopping, walks only the closing session's descendants, carries one cleanup outcome through recursion). If C1's close-of-parked-child actions and Move V2's cascade together cover them, record that and finish. Otherwise add a short milestone C4 for a `cascade_children(durable) -> Vec<ChildStop>` decision and its model.


## Concrete Steps

Work from the repository root, `/home/jonathan/Projects/mjolnir/.mj/clones/9936600094ac3003ccbae44ef34c6e45` in the parent's session (any clone works the same way). `cargo` is the mbx shim; do not set `CARGO_TARGET_DIR` and do not use `--release`. Each milestone's implementer is the only one building in its worktree.

Create one detached worktree per milestone at current `master`:

    git fetch origin
    git worktree add --detach .mj/worktrees/child-park origin/master
    git worktree add --detach .mj/worktrees/child-handback origin/master
    git worktree add --detach .mj/worktrees/child-borrow origin/master

Implementers commit on the detached HEAD in their worktree; the parent merges each finished milestone into `master` by commit ID. To bring a worktree up to date while work is in progress, merge (do not rebase): `git -C .mj/worktrees/child-park merge origin/master`.

Run a model's tests (example for C1; expect a nonzero count):

    cargo test -p brokk-mj-core child_park_machine
    ...
    test result: ok. N passed; 0 failed; M ignored

Run the deeper configurations only when changing the model's bounds:

    cargo test -p brokk-mj-core child_park_machine -- --ignored

Run `cargo test` outside the restricted sandbox; the suites use loopback sockets.


## Validation and Acceptance

Each milestone is accepted when all of the following hold. Its model test filter reports a nonzero number of tests, all base properties hold, each mutant test fails on purpose with a printed counterexample for its named property (the test passes because `assert_any_discovery` found it), and each known-defect test prints its counterexample. Each default model test takes under five seconds in the dev profile. `assert_acyclic` passes on the base model. The affected crates' existing tests listed in the milestone pass with the counts reported. `cargo clippy -p <crate> --all-targets -- -D warnings` passes for every changed crate, and `cargo fmt --all --check` passes.

To see a mutant work, run one mutant test with output: for example `cargo test -p brokk-mj-core child_park_machine::model::tests::housekeeping_park_preempts_worker_owner_mutant -- --nocapture` prints the action path that ends with a park stopping a worker that a replacement owns.

Before the parent pushes a milestone, the parent runs `request_review` on the merged result. Three non-clean review rounds in a row on one milestone trigger the design-fragility check-in described in `AGENTS.md`; pushing a clean subset first (for example the extraction without its fixes) is an acceptable way out.


## Idempotence and Recovery

The extraction steps are refactors and can be redone from `master` at any time. Worktrees can be removed with `git worktree remove .mj/worktrees/<name>` after their commits are merged. No step changes the database schema or wire protocol; if a C1b, C2 or C3 fix finds that it must, stop, record it in the Decision Log, classify the migration as compatible or breaking as `AGENTS.md` requires, and tell the parent before writing it.


## Artifacts and Notes

Reconnaissance reports, committed with this plan:

    .agents/docs/subagent-lifecycle/park-protocol-map.md     park, unpark, close, cascade, startup rejection
    .agents/docs/subagent-lifecycle/lease-handback-map.md    borrowers, IdleWorkspaceLease, handback settlement
    .agents/docs/subagent-lifecycle/defect-catalogue.md      81 fixed and 8 open defects, grouped by owned fact

Defect counts by the fact whose ownership was wrong (from the catalogue): G1 idle and answered 12; G2 who owns the child's worker 14; G3 report, handback and parent receipt 14; G4 who decides the child's recorded state 6; G5 close, destroy and cascade order 17; G6 borrower registration and idle lease 8; G7 first prompt and startup outcome 10.


## Interfaces and Dependencies

Use `stateright` 0.31 (already a dev-dependency of `mj-core`) and the helpers in `mj-core/src/model_check.rs` (`assert_acyclic`, `find_cycle`, `is_terminal`). Production calls the pure functions; tests are the only users of the models.

At the end of C1, `mj-core/src/state/child_park_machine.rs` exports at least:

    pub enum ChildLife { Running, Parking, Parked, Waking, Closing, Other }
    impl ChildLife { pub fn of(state: SessionState, park_running: bool, unpark_running: bool) -> Self }
    pub fn park_admission(input: &ParkAdmissionInput) -> ParkAdmission
    pub fn park_decision(input: &ParkInput) -> ParkDecision
    pub fn unpark_decision(state: SessionState, intent: Option<Phase>, liveness: Liveness) -> UnparkDecision
    pub fn wake_failure(liveness: Liveness, working_directory_missing: bool) -> WakeFailure
    pub fn startup_rejection(input: &StartupRejectionInput) -> StartupRejection

At the end of C2, `mj-core/src/state/handback_machine.rs` exports at least:

    pub fn local_finish_decision(facts: &LocalTurnFacts) -> LocalFinish
    pub fn record_local_handback(journal: &HandbackJournal, request: &Handback, review_open: bool) -> LocalHandbackRecord
    pub fn peer_finish_step(state: &PeerFinishState, outcome: PeerOutcome) -> (PeerFinishState, Vec<PeerEffect>)
    pub fn settle_child_step(image: &ChildFinishImage) -> Vec<ChildEffect>
    pub fn settlement_plan(image: &ChildFinishImage, identity: &FinishIdentity) -> SettlementPlan
    pub fn recover(durable: &DurableChildImage) -> Vec<ChildEffect>

At the end of C3, `mj-core/src/activity.rs` exports `idle_for(facts: &ActivityFacts, context: &IdleContext, now_ms: i64) -> IdleVerdict`, with `safe_to_replace_for` and `replacement_blockers` defined in terms of it, and `mj-core/src/state/borrow_machine.rs` exports at least:

    pub fn admit_registration(durable: &WorkspaceDurable, gate: RegistrationGate) -> Result<(), Refusal>
    pub fn borrowers_to_fence(durable: &WorkspaceDurable) -> Vec<(SessionId, FenceKind)>
    pub fn slot_available(durable: &WorkspaceDurable, kind: SubagentKind) -> Result<(), Refusal>

Use existing types (`SessionState`, `ActivityFacts`, `worker_restart_machine::Phase`, `OutboxRow`, `RowEvent`, `SubagentHandback`, `LocalFinishReceipt`) rather than copies. Where an existing type lives in a crate `mj-core` cannot depend on, define the smallest input struct in `mj-core` and convert at the call site.


Revision note (2026-12-07): corrected the C2 outbox property after the C2 implementer showed that a correction deliberately coexists with a peer-delivered plain report (Decision Log entry of the same date); recorded the start of C1, C2 and C3.
Revision note (2026-12-07, later): recorded C1 results, the refuted and confirmed park defects, #1807, the C2 projection move, and the C1 review and C1b decisions.
Revision note (2026-12-07, evening): recorded C2 and C3 results, issues #1808 to #1810, the brief-receipt design, the upload decision, and the wake cap fix assignment.
