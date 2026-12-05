# Check session Move, Restart and their lifecycle arbitration with a model checker

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It continues `.agents/plans/model-checked-relay-and-mailbox.md` (checked in), which did the same for the relay journal and the mailbox; this plan reuses that plan's method and its test helpers.


## Purpose / Big Picture

A Move transfers a running Mjolnir session to another target (another machine or container), to another profile, or to another harness on the same target. Move is the largest source of defects in Mjolnir: a review of fixes since 2026-09-01 found 58 distinct Move, Restart and Suspend defects, and 17 of them were about which operation owns a session while Move, Suspend, Restart, cancellation and daemon recovery overlap. Each was found by a user, a review or CI, one interleaving at a time.

After this plan, the decisions that Move, Restart and the session lifecycle make are pure functions that production calls, and a model checker explores every ordering of those decisions with crashes, lost replies, concurrent commands and target loss. Each past defect that was a protocol mistake becomes a mutant test: a test-only change that brings the defect back, which the checker must catch. A developer sees it working by running `cargo test -p brokk-mj-core move_machine` (and the later milestones' filters, named below): every property holds on current code, and each mutant fails with its named property.

Some milestones also fix known defects once their model reproduces them: the final-sync publication gap (#1758) in Milestone V2, and the missing distinction between a suspended and a permanently closed session that blocks the peer-route mail fix (#1752) in Milestone V3.


## Progress

- [x] (2026-12-05) Reconnaissance: protocol map of Move, in-place Move and Restart on `48e6d9249`, and a catalogue of 58 fixed defects since 2026-09-01 (sources in `Artifacts and Notes`).
- [x] (2026-12-05) Plan written.
- [x] (2026-12-05) User confirms scope and order (V1 and V4 in parallel; V2 takes over #1758 with live-checkpoints coordination).
- [ ] Milestone V1: Move operation and lifecycle ownership.
- [x] (2026-12-05) Milestone V4: worker replacement for Restart — landed on `origin/master` at `5f3669e0a` (`41333e0a2` merged with `ad708d7c0`); 112,523 unique / 178,764 total states, 12 mutants in 0.55s; follow-up #1764 filed for live native-ID mismatch recovery.
- [ ] Milestone V2: the source cut and the #1758 fix.
- [ ] Milestone V3: close kind, submission fence and #1752.


## Surprises & Discoveries

- Observation: the switchover (live-checkpoints Milestone 4, `48e6d9249`) did not add a lifecycle distinction between "suspended, will resume" and "closed for good". The daemon's in-memory close set still receives Suspend, Destroy and ordinary Restart alike.
  Evidence: `mj-daemon/src/server_runtime/run.rs:432`, `mj-daemon/src/daemon/lifecycle.rs:775`, `mj-daemon/src/daemon/restart.rs:57`.
- Observation: during in-place Move, "dispatch is held" has two durable representations with different owners: the worker's relay hold and the controller's store fence (`InPlaceMoveState`). Repair code reconciles them after reconnects rather than making them one fact.
  Evidence: `mj-core/src/state/session_move.rs:716`, `mj-session-runtime/src/session_manager/actor.rs:2914`, `.agents/plans/1722-unify-in-place-move-dispatch-hold-ownership.md`.
- Observation: some Move ownership facts live only in process memory, as global registries keyed by session ID: `move_owns_session`, `move_has_pending_queue` and `set_move_queue_hold` in `mj-session-runtime/src/session_manager/move_ownership.rs`. Recovery rebuilds them from durable phase and flags (`mj-controller/src/controller/move_session.rs:178`).
- Observation: confirmed ordering gap (#1758): `final_live_sync` gives up the live-sync slot when it returns (`mj-controller/src/controller/lifecycle.rs:807`). The controller takes the slot again (`:841`) before it pins the generation (`:859`), and ordinary publication is refused only after the pin row exists (`mj-store/src/database/session_mirrors.rs:63`).
- Observation: in V4 worker replacement, if a live replacement worker reports a different native session ID without proving the previous ID was unused (`replaced_unused_native_session_id`), `observe_worker_restart_outcome` rejects adoption and deliberately leaves `worker_restart_intents` pending (`mj-store/src/worker_lifecycle.rs:65-83,123-135`, pinned by `mj-session-runtime/src/session_manager/tests.rs:5651-5685`). Retiring the intent on mismatch would let the next actor reconnect bypass `observe_worker_restart_outcome` and overwrite `sessions.native_session_id` via `mark_session_worker_connected_with` (`mj-store/src/database/sessions.rs:2675`). While the mismatched worker stays alive, `mj restart` also refuses (`mj-controller/src/controller/worker_restart.rs:501,719-733`), so only worker death or teardown retires it.
- Observation: catalogue #33 (`8043956a3`) coordinates `safe_to_replace_for` (`mj-core/src/activity.rs:708`) with `IdleWorkspaceLease` (`mj-controller/src/controller/checkpoint/workspace_lease.rs`), outside the worker-restart intent module itself.


## Decision Log

- Decision: use the method of `.agents/plans/model-checked-relay-and-mailbox.md` unchanged. Each protocol's decisions move into a pure function that production calls; durable writes are effects whose results come back as events; recovery is a pure function of the durable image; Stateright explores the composition. Delete the old decision path when a decision moves; do not keep both.
  Rationale: about 20 ExecPlans have changed Move. A separate specification would drift from the code within weeks; checking the functions production runs cannot drift.
  Date/Author: 2026-12-05, parent agent (method chosen with the user for the relay and mailbox).

- Decision: model the forward protocol on `48e6d9249`. Do not model the replay paths kept for older records as forward behaviour: `session_restarts` rows with `container_upgrade: None`, the `MoveOperation.checkpoint` and `source_snapshot` readers for intents written before store revision 180, and `AcceptedOrigin::PresentUrlUnknown`. `begin_container_upgrade` still uses `session_restarts` with `container_upgrade: Some(...)`, and that use is current.
  Rationale: the live-checkpoints session, which owns the switchover, identified these as replay for older daemons; multiplying every forward state by old formats would make the model too large to check.
  Date/Author: 2026-12-05, parent agent.

- Decision: order the work by defect frequency and dependency. V1 (operation ownership, 17 catalogued defects plus 7 supersession defects) comes first. V4 (worker replacement) runs in parallel because its code is disjoint. V2 (the source cut) follows V1 because V1's recovery calls into final-capture recovery. V3 (close kind and #1752) follows V1 because the close kind becomes a fact owned by V1's lifecycle function.
  Rationale: the catalogue (see `Artifacts and Notes`) ranks lifecycle ownership, cancellation and recovery first.
  Date/Author: 2026-12-05, parent agent.

- Decision: capture content fidelity (which files, journal entries and mail a cut contains) and integration faults (filesystem, transport, Git, harness storage formats) are out of scope. The model treats a cut as one identified, verified-or-not artifact.
  Rationale: 7 of the 58 catalogued defects are integration faults that need real fixtures, not a protocol model; content fidelity is covered by checkpoint integration tests.
  Date/Author: 2026-12-05, parent agent.

- Decision: start Milestone V1 and Milestone V4 in parallel in separate worktrees; Milestone V2 takes over #1758 from the live-checkpoints session (coordinated before touching shared files).
  Rationale: user confirmed both recommendations; V1 and V4 touch disjoint code, and #1758's final-sync/pinning ordering gap is the exact protocol invariant V2 models.
  Date/Author: 2026-12-05, user / parent agent.

- Decision: in V4, preserve fail-closed behavior on persistent native-session identity mismatch (keep `worker_restart_intents` pending rather than silently retiring it) and treat a persistently mismatched live replacement as an explicit fail-closed terminal in the V4 liveness property (retirable once that worker dies or is torn down). Also add a mutant proving silent retirement on mismatch allows a reconnect to overwrite `native_session_id`. For #33 (`8043956a3`), compose existing `mj_core::activity::safe_to_replace_for` where clean without fabricating rules or editing `workspace_lease.rs`.
  Rationale: retiring the intent while the mismatched worker is alive would break native-session safety on the very next reconnect. Operational recovery UX for a stuck live mismatched worker is tracked in #1764 rather than folded into V4's behavior-preserving extraction.
  Date/Author: 2026-12-05, parent agent (after V4 implementer stop; #1764 filed).

- Decision: refine V1's "One side" property wording to match cross-target Move's boot-before-commit design: strict mutual exclusion in every state (`!(source && destination)`), only source before source stop, destination allowed to boot while source is stopped during `Restoring`/`DestinationStarting` (with crash recovery recognizing a matching `Running` destination and committing `DestinationOwns`), and only destination after `DestinationOwns` commits.
  Rationale: cross-target Move intentionally boots and verifies destination readiness while the source is stopped before committing `DestinationOwns` (`move_session.rs:5020-5090`, `:3794-3810`) so failed provisioning can still safely roll back once destination teardown is confirmed.
  Date/Author: 2026-12-05, parent agent (after V1 implementer check-in).

- Decision: after V4 review round 3, approve Option 1 to resolve the two caller/model mismatches cleanly rather than preserving them as quirks: (1) make automatic `upgrade_session_worker` retire its unstarted `Prepared` intent on `pre_stop(false) => Effect::RetireIntent` just like `upgrade_session_worker_for_suspend`, and (2) advance durable phase `Swapping -> AwaitingReadiness` immediately before invoking `start_worker` in `start_worker_durably_with_aws_profile`, closing the same-operation `Swapping` duplicate-start window without new schema or phases, and model same-operation retries at `Swapping` as well.
  Rationale: user approved Option 1 at the 3-round design-fragility check-in; unifying both callers removes a real pre-existing ambiguous-start duplicate-launch bug and makes one effect mean one action.
  Date/Author: 2026-12-05, user / parent agent.


## Outcomes & Retrospective

- **Milestone V4 (landed `5f3669e0a`, code commit `41333e0a2`):** extracted worker-replacement decisions (`admission`, `launch`, `before_start_worker`, `pre_stop`, `snapshot_readiness`, `is_observable`, `step`, `native_identity`, `recovery`, and `Phase::transition`) into `mj-core/src/state/worker_restart_machine.rs` and wired all daemon/controller/store/session-runtime/worker-staging callers. Model-checking explored 112,523 unique / 178,764 total states with `assert_acyclic` and 12 mutants passing in 0.55s. Review and modeling surfaced and resolved two real production issues: automatic `upgrade_session_worker` now retires its unstarted `Prepared` intent on pre-stop failure, and both `start_worker_durably_with_aws_profile` and `restart_owned_worker` now advance `Swapping -> AwaitingReadiness` before invoking worker launch, closing the same-operation ambiguous-start duplicate-launch window. Deliberate fail-closed retention of `worker_restart_intents` on a live native-session identity mismatch is preserved and tracked for an explicit operator recovery path in #1764.


## Context and Orientation

Terms used in this plan:

- A session is one agent conversation. Its worker (`mj-worker`, one per session) runs the harness (the coding agent process, such as Claude Code or Codex) and owns the relay journal, a durable log of commands and outcomes.
- The daemon (`mj daemon-run`; crates mj-daemon over mj-controller) owns the SQLite store and orchestrates lifecycle operations: Move, Suspend, Resume, Restart, Destroy.
- The session actor (`mj-session-runtime/src/session_manager/actor.rs`) is the daemon-side task that owns one session's relay connection and serializes submissions to the worker.
- A target is where a worker runs: this machine, a container, an SSH host or an EC2 host.
- A cut (final checkpoint) is the captured state of a session at one point: its workspace files, journal position and pending mail. After the live-checkpoints switchover, a cut is a published mirror generation (`session_mirrors`), pinned by a row in `session_suspend_generations` so that no later publication can replace it until the operation commits.
- A dispatch hold stops the worker from starting queued commands. A fence is the controller's durable record that it holds dispatch for an in-place Move.
- Cross-target Move goes through phases recorded in `MoveOperation.phase` (`mj-core/src/state/session_move.rs:418`): Capturing, Transferring, Restoring, DestinationStarting, DestinationOwns, SourceRetired, QueueAdmitted, DispatchReleased, Completed, Failed, Cancelled. Ownership passes to the destination when the store transaction that records DestinationOwns commits together with the destination session record (`mj-store/src/database/session_move.rs:521`), not when the destination answers a readiness request. `queue_admission_started` is an irreversible boundary: a retry after it must use the same destination and queue choice (`mj-core/src/state/session_move.rs:1007`).
- In-place Move keeps the environment and worker and reloads the harness. Its controller-side state is `InPlaceMoveState` (`mj-core/src/state/session_move.rs:716`): Unfenced, HoldingDispatch, DestinationCommitted, HandoffComplete, SettledOnDestination, each fenced state naming the worker relay store ID it expects.
- Ordinary Restart replaces the worker in place, keeping journal, native files and checkout, through `LifecycleKind::Restart` admission and `worker_restart_intents` rows with phases prepared, swapping and awaiting_readiness (`mj-controller/src/controller/worker_restart.rs:676`, `mj-store/src/database/worker_restart.rs`, `mj-store/src/worker_lifecycle.rs:87`). It takes no checkpoint.
- A mutant is a test-only wrapper that removes one protecting rule from a pure function; its test asserts that the checker finds a counterexample for a named property.

Key entry points: acceptance at `mj-controller/src/controller/move_session.rs:2359` to `:2593`; cross-target execution from `:4918`; in-place execution from `:4322`; final capture in `mj-controller/src/controller/lifecycle.rs:587` to `:900`; startup recovery through `load_move_recovery` and `move_recovery_owner` (`mj-store/src/database/session_move.rs:580` to `:620`), then `recover_move_managed_controlled` (`mj-controller/src/controller/move_session.rs:3504`) and `recover_move_final_capture` (`mj-controller/src/controller/lifecycle.rs:3462`); Restart admission at `mj-daemon/src/daemon/restart.rs:27`. Existing pure decisions to start from: `move_recovery_owner` (`mj-store/src/database/session_move.rs:588`) and `classify_orphaned_in_place_move_hold` (`mj-session-runtime/src/session_manager/move_ownership.rs:21`).

Test helpers: `mj-core/src/model_check.rs` provides `assert_acyclic` (no execution loops forever), `find_cycle` and `is_terminal`. Properties that must hold when a run ends are written `always(!is_terminal || settled)`. Environment actions that can recur spend a fault budget, and no action may leave the state unchanged. Examples: `mj-core/src/relay/dispatch_machine/model.rs`, `mj-core/src/relay/dispatch_machine/steering_model.rs`, and the model tests in `mj-core/src/mailbox/delivery_machine.rs`.


## Plan of Work

Rules for every milestone, carried over from the relay and mailbox plan: the step function is pure; durable writes are effects whose results return as events; recovery is a pure function of the durable image; when a decision moves into a pure function, delete the old code path. Do not change persisted formats, the store schema or the wire protocol, except where a milestone below says so. If the model finds a new violation in current code, stop: write the counterexample, the property and an analysis to the report directory and message the parent; do not fix it without the parent's decision.

Milestone V1, Move operation and lifecycle ownership. Create `mj-core/src/state/move_machine.rs` with three pure layers. The first is `step` over the Move operation (phase, in-place state, cancellation request, queue choice, `queue_admission_started`, accepted origins, destination identity), taking events such as acceptance, capture published or failed, transfer done, destination ready or failed, ownership committed, source retired, queue admitted, reload committed or failed, cancellation and retry. The second is `recover(image)`, which decides from the durable image what startup recovery does for each session: which owner recovers it (today `move_recovery_owner`), and which continuation `recover_move_managed_controlled` takes (settle the in-place fence, recover the final capture, resume after ownership, recognise a ready destination, roll back an uncommitted destination once its teardown is confirmed, or wait for an explicit retry). The third is `admit`, the lifecycle arbitration between Move, Suspend, Restart, Destroy, cancellation and child handback for one session: which request is admitted, refused or supersedes the current operation. The controller, the store's recovery loader and the daemon's admission call these functions.

The model, in `mj-core/src/state/move_machine/model.rs`, composes them with an environment: a source and destination worker that can be alive, dead or unreachable; a worker dispatch hold whose relay store ID can change when the worker is recreated, with lost acknowledgements; destination provisioning whose teardown can be confirmed or uncertain; daemon crash between any two durable writes; lost or delayed replies to reload, restore and readiness requests; concurrent Suspend, Restart, Destroy, cancellation, child handback and a retried Move that omits options; and daemon handoff closing admission. The cut is abstract here: final capture either publishes a pinned generation or fails.

V1 properties. One owner: at every point at most one operation owns a session's disposition, and recovery assigns the same owner. Consent: a source is torn down only with durable consent for that exact operation. One side: source and destination harnesses never run concurrently; before final capture stops the source only the source may run, during `Restoring`/`DestinationStarting` the destination may boot while the source is stopped (with recovery committing `DestinationOwns` if it reaches `Running` before a crash), and after `DestinationOwns` commits only the destination may run. Safe rollback: the source never restarts while the destination's teardown is unconfirmed. Irreversible boundaries: ownership once committed is never undone, and after queue admission starts the destination and queue choice never change. Monotonic outcome: a committed outcome is never reversed by later cleanup. Hold ownership: a dispatch hold or a closed child admission is released only by the operation that owns it, and none outlives its operation's settlement. Scoped cancellation: cancelling one operation never affects its successor. Queue once: queued commands are admitted to exactly one worker store. Every durable state has a recovery continuation. Liveness: once faults stop and targets are reachable, every accepted operation reaches Completed, Failed with a recoverable intent, or an explicit retry state; `assert_acyclic` holds.

V1 mutants, from the defect catalogue (fixing commit in brackets): Suspend supersedes Move while the destination starts [59b3ff06f]; crash between the session and operation commits [4c3c932a6]; cancellation treated as close authority [f2c1033af]; cancelled in-place Move with no fence left Closing [67f91b0cc]; crash between Move resolution and the Closing-to-Error disposition [e72c9281e]; cancellation that does not reopen child admission [f4f419ce0]; a prior completed receipt taken as current ownership [9aa048217]; reload settlement and hold release outside lifecycle admission [3fe00362e]; failed reload then Restart disagreeing over the hold's lifetime [321734283]; cleanup failure overriding a committed reload [96e844d37]; retry defaulting the queue choice instead of the locked one [d4d03b713]; retry refusing a changed policy after the source was sealed [8de4dde8d]; Move of a child racing its handback [2985bdd6b, 76a100a9f]; refusal and cancellation using mismatched operation identity [42657bfc9]; source lookup failure after acceptance dropping ownership [2d0cc1632]; a phase with no recovery continuation [5afd44831]. Where a defect cannot be expressed as a wrapper around the pure functions, record that in `Surprises & Discoveries` and keep only the property.

Milestone V4, worker replacement for Restart, runs in parallel with V1 by a separate implementer because its code is disjoint (`worker_restart.rs`, `mj-store/src/database/worker_restart.rs`, `mj-store/src/worker_lifecycle.rs`). Create `mj-core/src/state/worker_restart_machine.rs` with `step` over the restart intent (phases prepared, swapping, awaiting_readiness, plus retirement and activation) and the pure core of `observe_worker_restart_outcome` (matching target, readiness or failure, phase, desired build, native session identity adoption). Model faults: worker death at each phase, daemon crash before and after the stop, readiness from a wrong build, a replaced but unused native session ID, and a concurrent Move that owns the source environment (Restart must refuse it, `mj-daemon/src/daemon/restart.rs:69`). Properties: Restart never takes a checkpoint and preserves journal, native files and checkout; an unstarted intent retires cleanly after a crash; a wrong-build or failed observation never activates an intent; a native ID is adopted only when the replaced one was unused; every intent settles. Mutants come from the catalogue where expressible, such as idle-goal admission interpreted independently of replacement [8043956a3].

Milestone V2, the source cut. Extend the V1 machine, or add `mj-core/src/state/source_cut_machine.rs`, for barrier preparation, final live sync, generation pin, verification, seal and rollback (`mj-controller/src/controller/lifecycle.rs:540` to `:900`), and the stopping of children before the cut. Model concurrent ordinary mirror publication, capture failure, verification failure, crash at each step, cancellation during the cut, and source loss. Properties: no cut is accepted from a generation that a later publication replaced; final sync and pin form one exclusion interval; a pin is released when its owner settles; independent children are not stopped before the parent's cut is verified; teardown requires a verified recovery copy. The #1758 gap first appears as a known-defect test asserting that the checker finds it; then hold the live-sync slot from final sync through the pin write, and the test becomes a mutant. Coordinate with the live-checkpoints session, which tracks #1758, before taking it. Mutants: children stopped before verification [cac165fda]; cleanup trusting publication without verifying the copy [b93d4ca74, 458ce2a66]; rollback intent ignored after a crash [69a636967]; unpublished capture treated as available [77cc93e54].

Milestone V3, close kind and submission fence. Make "suspended, will resume", "closed for good" and "restarting" a fact owned by V1's lifecycle function instead of the shared close set, and fence each worker submission at the session actor on it (`mj-session-runtime/src/session_manager/actor.rs:2481` to `:2543`). Then implement #1752 in `mj-core/src/mailbox/delivery_machine.rs`: a peer catch-up records a send that already happened; one settlement function, used by the catch-up insert and by every recipient transition, keeps an attempted row pending while the recipient can resume and settles it uncertain when it will not, so both orders of catch-up and transition reach the same state. The mailbox model's known-defect test for #1752 becomes a mutant. This milestone changes daemon behaviour and may need a store revision; classify any migration as AGENTS.md requires. Coordinate with the live-checkpoints session before editing `actor.rs` or `lifecycle.rs`.


## Concrete Steps

Work in the repository root. `cargo` is the mbx shim; do not set `CARGO_TARGET_DIR` and do not use `--release`. Each milestone's implementer is the only one building in its worktree.

    cargo test -p brokk-mj-core move_machine
    cargo test -p brokk-mj-core worker_restart_machine
    cargo test -p brokk-mj-core source_cut_machine
    cargo test -p brokk-mj-core mailbox::delivery_machine
    cargo clippy -p brokk-mj-core -p brokk-mj-controller -p brokk-mj-store -p brokk-mj-daemon -p brokk-mj-session-runtime --all-targets -- -D warnings

Check the test count after every filtered run; a filter that matches nothing still reports success. Confirm the package names with `cargo metadata --no-deps --format-version 1` if a `-p` name is rejected; this workspace prefixes packages with `brokk-`.


## Validation and Acceptance

For each milestone: every property holds on the code as changed; each named mutant fails with its property; the existing Move, Restart, Suspend, checkpoint and lifecycle tests pass unchanged, because extraction does not change behaviour except where a milestone says so. Run the affected crates' tests with the `-p` filters above and the existing Move tests (`cargo test -p brokk-mj-controller move_session`, `cargo test -p brokk-mj-controller lifecycle`, `cargo test -p brokk-mj-daemon restart`). Report state counts and run times; keep model run times comparable to the relay and mailbox models by tightening bounds rather than ignoring tests. V2 and V3 add end-to-end evidence for their behaviour changes in an isolated `--instance`.


## Idempotence and Recovery

The extraction milestones change no persisted data and can be repeated. V3 may add a store revision; its migration follows the compatibility rules in AGENTS.md and is tested with isolated `MJ_CONFIG_DIR` and `MJ_DATA_DIR`.


## Artifacts and Notes

Reconnaissance on `48e6d9249`, kept in the parent session's report directories: the protocol map, `.mj/agents/94178f0ea32c01da954a35a3f8c6c57c/move-protocol-map.md`, and the defect catalogue, `.mj/agents/2756bc73fc332183a979e4e0a918c78a/move-bug-catalog.md`. These directories are not committed; the facts this plan relies on are repeated above.

Catalogue classes, by count of 58: lifecycle ownership, cancellation and recovery, 17; captured state and restore fidelity, 12; resources, prerequisites and placement, 9; supersession and operation identity, 7; integration, filesystem and runtime, 7; failure publication and barrier release, 4; projection and configuration, 2. The smallest fault set that reproduces most protocol defects: a crash at every durable or external-effect boundary; concurrent lifecycle commands, cancellation and handback with reordered completion; lost or delayed acknowledgements with retries under the same operation identity; stale snapshots or concurrent worker changes; and external refusal or target loss.

Known open defects that the models must not treat as intended rules: #1758 (final-sync slot released before the pin; quota Move `request_stop` without a barrier cut; export cancellation) and #1754 (a stale worker can write projection pages after a restore).


## Interfaces and Dependencies

No new crates; Stateright is already a test dependency of mj-core. New modules: `mj_core::state::move_machine` (V1), `mj_core::state::worker_restart_machine` (V4), and the source cut in V2. The controller, store recovery loader, daemon admission and session actor become callers of these functions. `move_recovery_owner` moves from mj-store into `move_machine`, and the store calls it.
