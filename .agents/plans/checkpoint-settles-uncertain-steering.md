# Let a checkpoint settle or carry an uncertain steer instead of refusing

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

Mjolnir saves a "checkpoint" of a session (its workspace, its conversation and its worker's relay state, packed into an archive) whenever it restarts, suspends, moves or upgrades the session's worker. Today the worker refuses to start a checkpoint while a "steer" is unsettled, and the whole operation fails with "Resolve uncertain steering delivery before checkpointing or moving this session". A steer is a message the worker injects into a turn that is already running, for example a user prompt typed while the agent works or a mailbox wake. Until the harness confirms or returns it, the worker does not know whether the agent received it.

On 2026-12-03 a user restarted a busy Antigravity coordinator session and the restart failed with exactly that error. The worker was never upgraded, and the failure was invisible; a separate change fixes the visibility. The refusal is mostly self-inflicted. Restart asks for the checkpoint first and only then cancels the running turn, and the cancel is what would have settled the steer.

After this change, a restart, suspend, move or worker upgrade of a session with an unsettled steer succeeds. While the barrier waits, the running turn is cancelled for operations that interrupt, and most steers settle to a definite outcome (delivered, or returned to the queue). When delivery stays genuinely unknown, the checkpoint records that fact. The restored session shows the same "delivery uncertain" state, and the prompt stays held until the user chooses to retry it (it might then run twice) or remove it (it might then never run). Nothing is retried or dropped automatically. To see it working, run the controller and worker tests named in Validation, and the isolated-instance scenario in Milestone 3, where `mj restart` on a session with an uncertain steer exits successfully and the prompt is still held with its retry and remove controls.


## Progress

- [x] Parent-requested cleanup: centralized steering facts and formatted checkpoint capture; uncertain steering (3), controller pending (1) and deferral (1), restore (1), schema (1), and four-crate clippy passed.

- [x] (2026-12-03 18:40Z) Diagnosis of the live failure and read-only reconnaissance (findings summarized in Context and Orientation).
- [x] Milestone 1: Pending waits at the barrier; relay, Antigravity and controller cancellation/deferral regressions pass.
- [x] Milestone 2: protocol 103 capability, schema 18, cut capture, restore seed and deferred admission implemented; targeted compatibility, restore and in-place Move tests pass.
- [x] Milestone 3 attempted: existing fakes cannot produce an uncertain steer through the isolated CLI without a new harness; rely on the integration coverage (see Surprises). No daemon was started.
- [x] Outcomes & Retrospective written.


## Surprises & Discoveries

- Observation: the existing reliability-lab fake ACP advertises goal control only and processes requests synchronously; it implements no steering request. The ACP driver fake in unit tests is an in-process duplex transport and cannot be launched by the isolated CLI instance. An uncertain-steer end-to-end case is therefore unavailable without adding a new fake harness; use the planned integration coverage instead.
  Evidence: tests/e2e/reliability_lab.py:680-750; mj-worker/src/acp/tests.rs:11000.

- Observation: Defer previously seeded no queued prompts and admitted all of them later. The held prompt needs to be seeded and skipped by deferred admission, including fresh-native Resume as well as Move.
  Evidence: mj-checkpoint/src/checkpoint/restore.rs and mj-controller/src/controller/resume.rs and move_session.rs.

- Observation: the checkpoint that blocked the live restart at 16:45:57 UTC cannot be identified after the fact; the worker had already pruned the steering record, and the steer visible at 17:20 came later.
  Evidence: relay ordinal 1183824 (steer auto-steer-2280e6…) follows transcript position 1183811 at 17:07:34 UTC.
- Observation: archive restore is not the worker-restart path. A plain worker restart reopens relay-state.json and the journal, and keeps `snapshot.steering`; that is what `uncertain_steering_survives_restart_and_requires_explicit_retry` (mj-worker/src/relay/tests.rs:735) proves. An archive restore builds a fresh relay snapshot from `RestoredRelaySeed`, which has no steering field. A held prompt would therefore become an ordinary queued prompt and be promoted automatically, which is the duplicate delivery the refusal exists to prevent.
  Evidence: mj-core/src/relay.rs:456-507 (seed fields), mj-worker/src/relay.rs:1036-1145 (fresh snapshot, steering None), mj-worker/src/relay/commands.rs:3413-3454 (promotion).


## Decision Log

- Decision: extend `worker_upgrade_defers_a_busy_turn_and_keeps_steering_on_the_same_connection` for the interrupting controller barrier rather than duplicating its steering setup in the close test.
  Rationale: it already creates a real pending steer against the same scripted worker and exercises the same `wait_for_checkpoint_barrier` path; the separate close test remains passing.

- Decision: negotiate uncertain-steering preservation on each BeginCheckpoint request, using an optional false-by-default field and a new relay protocol version. New controllers set it only for capable workers; old-shaped requests still reject Unconfirmed steers.
  Rationale: an old controller otherwise silently writes an archive without the uncertainty and restores the held prompt as runnable. Parent approved 2026-12-03.

- Decision: keep the refusal's purpose (no automatic duplicate, no silent loss) and remove the refusal itself, by settling Pending steers inside the barrier and carrying Unconfirmed steers through the archive.
  Rationale: the user asked for a way other than blocking. Making the daemon wait for settlement would hold a daemon-owned operation for an unbounded time, which AGENTS.md forbids for the control plane. Treating turn end as proof of non-delivery is false for ACP and Antigravity steering. Harness-side delivery receipts would remove the ambiguity entirely, but neither ACP nor Antigravity offers them.
  Date/Author: 2026-12-03, parent session.
- Decision: a new archive schema, 18 (`ARCHIVE_SCHEMA_VERSION_UNCERTAIN_STEERING`), is declared only when an archive carries an uncertain steer, following the schema 13 to 17 precedent.
  Rationale: canonical and seed types use `deny_unknown_fields`. Older readers must reject such an archive with an explicit version error rather than restore the prompt as runnable. Archives without the field stay readable by older builds.
- Decision: a prompt held by an Unconfirmed steer is not "work in flight" for quiet and checkpoint predicates; a prompt held by a Pending steer is.
  Rationale: an Unconfirmed hold cannot progress without the user, so counting it as work would defer every routine checkpoint and idle worker replacement until the user acts. A Pending steer is still settling, and the routine checkpoint should name that as its wait reason.
- Decision: the queue disposition the user chose for a restore still governs the held prompt. Restore and Defer keep it held with its uncertainty. An explicit Discard drops it like any queued prompt.
  Rationale: Discard is the user's explicit choice and already means "do not run queued input".


## Outcomes & Retrospective

The checkpoint now waits for a Pending steer, or preserves an Unconfirmed steer at the cut without automatic replay. Protocol 103 makes preservation an explicit request capability so older controllers retain the safe refusal. The archive and restore tests cover Restore, Defer, Discard, schema pairing and schema 17, and the worker covers retry, removal and in-place Move. The CLI end-to-end scenario could not be driven by existing fakes; no test daemon was started.


## Context and Orientation

Terms. A "worker" (crate `mj-worker`, Cargo package `brokk-mj-worker-runtime`) runs one session's harness, the coding agent process such as Claude Code, Codex or Antigravity's `agy`, and owns the session's "relay": a durable journal plus a snapshot (`RelaySnapshot`, in mj-core/src/relay/snapshot.rs) of prompts, queue, turn state and steering. The "daemon" (mj-daemon over mj-controller) is the control plane; it asks the worker for checkpoints through relay commands. A "checkpoint barrier" is the worker-side state in which the worker has stopped admitting new work, so the controller can cut a consistent archive. The controller submits `RelayCommand::BeginCheckpoint`; the worker queues the barrier and promotes it to active once the session is quiet. The controller polls `checkpoint_barrier_is_ready` (mj-controller/src/controller/checkpoint/workspace_lease.rs:329).

Steering state. `SteeringOperation { command_id, active_prompt_id, queued_prompt_id, status, message }` with `SteeringStatus` Pending, Unconfirmed, Failed, Applied or Resolved (mj-core/src/relay/snapshot.rs:528-551). `holds_queue()` is true for Pending and Unconfirmed: the queued prompt (`queued_prompt_id`) is held and must not be promoted. Pending means the steer was submitted and no outcome is known yet. Unconfirmed means the outcome can no longer be learned (transport error, cancelled response, a two-second post-turn wait that expired; see mj-worker/src/acp/drive.rs:2037-2145 and mj-worker/src/acp/session.rs:56-105,1320-1365,1649-1666). The user resolves Unconfirmed with `RelayCommand::ResolveSteering` (retry; mj-worker/src/relay/commands.rs:566-600), which requires no active prompt, or by removing the queued prompt (mj-core/src/relay/snapshot/apply.rs:2431). The chat surface renders these controls (mj-chat/src/chat/turn_control.rs:112-252).

Where the refusal lives. Admission rejects `BeginCheckpoint` outright when `steering.holds_queue()` (mj-worker/src/relay/commands.rs:525). The scheduler also rejects every queued checkpoint while steering holds the queue (commands.rs:2291-2301). The barrier promotion predicate refuses to promote while steering holds the queue (commands.rs:2303-2325), and the checkpoint-only dispatch path has its own promotion (commands.rs:2572-2640). New automatic steers are already suppressed while a checkpoint is queued (commands.rs:2547-2555).

Controller order. `latched.rs` (mj-controller/src/controller/checkpoint/latched.rs, around line 504) submits `BeginCheckpoint` and then calls `wait_for_checkpoint_barrier` (mj-controller/src/controller/checkpoint/barrier.rs:93-200). For `BarrierBusyPolicy::InterruptWhileRunning` (Restart, Close, explicit Suspend), that loop submits `RelayCommand::CancelTurn` when the session is working. For routine checkpoints (`DeferWhileRunning`), it asks `routine_checkpoint_wait` (mj-core/src/activity.rs:827-857) and defers with `CheckpointWait::WorkInFlight` or `ProviderWork`. Activity facts count the whole queue length as queued work (mj-core/src/relay/snapshot.rs:1089-1100), so a held prompt counts as work today for both statuses.

What cancel does to a Pending steer. ACP steering RPC: an injected response gives Applied; promptRequired gives Resolved (returned); a definite rejection gives Failed; transport or unexpected errors give Unconfirmed. Antigravity concurrent-prompt steering returns a still-preparing steer on cancel. A sent steer is Applied after a clean EndTurn handoff; otherwise the promoted prompt's own response decides, and a cancelled response gives Unconfirmed. Claude's turn-end hook returns a Pending steer on the targeted turn end. Reconnaissance did not prove that no path leaves Pending in an otherwise quiet relay. Milestone 1 tests each mode, and a Pending that never settles must surface as the existing visible barrier timeout, never as a silent hang.

Archive and restore. The controller builds a `CanonicalSessionSnapshot` (mj-core/src/archive.rs:451-485) at the barrier, with queued prompt payloads and mailbox supplemented at the cut (latched.rs:646-714, mj-worker/src/relay/checkpoint_hold.rs:215-265). Restore chooses a queue disposition (Restore, Defer, Discard, DiscardDeferringMail) in `relay_seed_for_restore` (mj-checkpoint/src/checkpoint/restore.rs:40-83) and writes a `RestoredRelaySeed` (mj-core/src/relay.rs:456-507). In-place Restart (mj-controller/src/controller/resume/in_place.rs:89,405-410), Suspend to Resume, and cross-target or cross-harness Move (mj-controller/src/controller/resume.rs:784-800,948-963,1007-1081; move admission in mj-controller/src/controller/move_session.rs from line 4737) all clear relay state and restore from the seed. A live in-place Move uses a separate worker-owned hold and keeps the journal (mj-worker/src/relay/commands.rs:674-719; mj-worker/src/relay/in_place_move_tests.rs:302). Archive schema constants live in mj-core/src/archive.rs:10-63. The writer picks the schema in mj-checkpoint/src/archive.rs near line 1210, and the reader validates field/schema pairing near line 2070. `CanonicalQuotaInput` (schema 17) is the closest precedent: steered input that must survive restore.

Compatibility. The request gains a protocol-gated preservation capability; existing commands remain: `BeginCheckpoint`, `CancelTurn` and `ResolveSteering` exist. A new controller talking to an old worker still gets the old rejection; that is acceptable, because the next successful replacement installs the new worker and the surfacing change makes the refusal visible. An old controller talking to a new worker submits normally and benefits from Milestone 1. Milestone 2 is a persisted-format change (archive schema 18 and a new optional seed field) and must follow the schema rules above. The operational snapshot already carries steering on the wire; protocol 103 gates the new request field, as recorded in the Decision Log.


## Plan of Work

Milestone 1, Pending settles inside the barrier. In mj-worker/src/relay/commands.rs, stop rejecting `BeginCheckpoint` at admission when the steer is Pending. Leave the Unconfirmed rejection until Milestone 2. In the scheduler around line 2291, reject queued checkpoints only for Unconfirmed until Milestone 2, and never for Pending. In the promotion predicate (2303-2325), and in the checkpoint-only promotion path (2572-2640), keep a queued barrier waiting while the steer is Pending. Confirm that the queued barrier still suppresses new automatic steers and promotion of the held prompt, so a settled "returned" steer does not start a new turn ahead of the barrier. Today queued controls ahead of the barrier run first, and a returned prompt must not. In mj-core/src/activity.rs, add a `CheckpointWait::SteeringSettling` variant, returned by `routine_checkpoint_wait` when a Pending steer exists, so a deferred routine checkpoint names it. Add the steering fact to `ActivityFacts` in snapshot.rs rather than recomputing it in the controller. The controller's interrupting path needs no new code: its existing `CancelTurn` drives settlement, and `checkpoint_barrier_is_ready` becomes true once the worker promotes the barrier.

Milestone 2, Unconfirmed is carried, not refused. Add to `CanonicalSessionSnapshot` (mj-core/src/archive.rs) an optional `uncertain_steering: Option<CanonicalUncertainSteering>` holding the steering `command_id`, the held `queued_prompt_id`, the original `active_prompt_id` and the user-facing `message`. Use `#[serde(default, skip_serializing_if = "Option::is_none")]` and `deny_unknown_fields`, with validation that the held prompt is present in the archived queue. Add `ARCHIVE_SCHEMA_VERSION_UNCERTAIN_STEERING: u32 = 18`, declared by the writer whenever the field is present (it supersedes 17, which an archive with both still satisfies, because readers accept 18 for every earlier field). The reader enforces the pairing both ways, as for 17. Fill the field in latched.rs from the barrier operational snapshot at the cut, only when status is Unconfirmed. The snapshot already carries it; checkpoint_hold.rs needs no additional field. A Pending steer cannot reach the cut after Milestone 1. Add the same optional field to `RestoredRelaySeed`. `relay_seed_for_restore` copies it when the disposition keeps the held prompt (Restore, Defer) and omits it, dropping the prompt, for Discard and DiscardDeferringMail. In the worker's fresh-snapshot path (mj-worker/src/relay.rs:1036-1145), seed `snapshot.steering` with status Unconfirmed and the held prompt's dispatch and receipt identity, so `ResolveSteering` and queued-prompt removal work unchanged. Promotion then stays blocked by `holds_queue()` with no new check. For deferred Move admission (move_session.rs), a held prompt must not be admitted as runnable. Keep the Unconfirmed rejections for requests without the negotiated preservation field. Let the promotion predicate treat Unconfirmed as quiet when no turn is running. Exclude a prompt held by an Unconfirmed steer from the activity-facts queue count, so routine checkpoints, idle worker replacement and moves treat the session as quiet. Audit the live in-place Move hold for the same refusal and the same carry-over. The journal is kept there, so the existing worker-restart persistence may already cover it; prove it with the in-place Move test.

Milestone 3, end to end. In an isolated instance (`mj --instance steer-ckpt`, with `MJ_CONFIG_DIR`, `MJ_DATA_DIR` and `MJ_SESSION_ID` cleared as AGENTS.md requires), use the recorded or fake ACP harness that the worker's ACP tests already use. Leave a steer Unconfirmed, for example with a steering RPC that fails with a transport error. Then run `mj restart`, `mj suspend` plus `mj resume`, and a same-target `mj move`, and check each time that the operation succeeds and the held prompt is still held with its retry and remove controls. If the existing e2e harness cannot drive an uncertain steer without a live provider, record that in Surprises and rely on the integration tests from Milestones 1 and 2. Do not invent a new fake framework.


## Concrete Steps

Work from the repository root. Build and test on the dev profile, outside the sandbox (the suites use loopback sockets).

    cargo test -p brokk-mj-worker-runtime relay::tests::uncertain_steering
    cargo test -p brokk-mj-worker-runtime relay::tests::a_harness_turn_holds_the_checkpoint_barrier
    cargo test -p brokk-mj-worker-runtime acp::tests::antigravity_cancel
    cargo test -p mj-controller checkpoint::tests
    cargo test -p mj-checkpoint checkpoint::tests::restore_seeds_the_relay_frontier
    cargo clippy -p brokk-mj-worker-runtime -p mj-controller -p mj-checkpoint -p mj-core --all-targets -- -D warnings

Each filter must report at least one test run; a filter that matches nothing reports success and proves nothing. Adjust the filter names to the actual module paths, and record the counts in Artifacts.


## Validation and Acceptance

Milestone 1 is accepted when two extended tests pass. First, a worker relay test: a Pending steer plus a queued `BeginCheckpoint` leads to no rejection; after the turn is cancelled the steer settles, and the barrier then becomes ready with the returned prompt still queued and not started. Extend `a_harness_turn_holds_the_checkpoint_barrier_until_it_settles` (mj-worker/src/relay/tests.rs:4775) or `cancel_turn_bypasses_a_pending_checkpoint_without_steering_the_queue` (:7889). Second, an Antigravity ACP test, extending `antigravity_cancel_after_prompt_steering` or `antigravity_cancelled_handoff_returns_steer` (mj-worker/src/acp/tests.rs:10972-11008): an interrupting checkpoint over a sent steer reaches a ready barrier. A controller test extending `a_close_checkpoint_cancels_a_running_turn_without_restarting_the_worker` (mj-controller/src/controller/checkpoint/tests.rs:1678) must show that Restart's barrier no longer fails on a Pending steer. A routine checkpoint over a Pending steer defers with `SteeringSettling`, extending `a_deferred_routine_checkpoint_leaves_no_stage_on_its_target` (:3121).

Milestone 2 is accepted when four things hold. First, an Unconfirmed steer survives archive and restore: extend `restore_seeds_the_relay_frontier_and_can_discard_queued_prompts` (mj-checkpoint/src/checkpoint/tests.rs:4585) to show that Restore and Defer keep the hold and Discard drops the prompt. Second, a restored worker shows Unconfirmed, does not promote the held prompt, and accepts `ResolveSteering`: add an archive-seeded variant beside `uncertain_steering_survives_restart_and_requires_explicit_retry`. Third, the archive schema pairing is enforced both ways, and an archive at schema 17 still restores: extend the schema test at mj-checkpoint/src/checkpoint/tests.rs:4947. Fourth, `cross_harness_commit_survives_worker_replacement_and_a_daemon_restart` (mj-controller/src/controller/move_session/tests.rs:2275), or the in-place Move test at relay/in_place_move_tests.rs:302, covers a held prompt across a move. These are integration tests (archive format against its readers; relay journal against restore) and tricky-condition tests (partial delivery, cancellation timing), which AGENTS.md permits.

Overall acceptance is the Milestone 3 scenario, or the integration tests if the scenario cannot be driven. `mj restart` on a session with an uncertain steer completes, the session runs on the restored worker, and the chat shows the uncertain-delivery notice with retry and remove.


## Idempotence and Recovery

All changes are code and tests; rerunning tests is safe. Do not touch the default instance or live sessions. An isolated instance is stopped with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID mj --instance steer-ckpt daemon stop`, and you then confirm its daemon PID exited. If Milestone 2's archive change has to be reverted after any archive at schema 18 was written in testing, those test archives become unreadable to the reverted build by design. Delete the isolated instance rather than migrating it.


## Artifacts and Notes

Milestone 2: `uncertain_steering` 3 passed (worker archive-seed, old/new request, in-place move); `restore_seeds_the_relay_frontier_and_can_discard_queued_prompts` 1 passed (schema pairing and policies; actual schema 17 restore also passed).

Milestone 1 focused filters: `cancel_turn_bypasses_a_pending_checkpoint_without_steering_the_queue` 1 passed; `a_harness_turn_holds_the_checkpoint_barrier` 1 passed; `acp::tests::antigravity_cancel` 3 passed (one extended with the checkpoint barrier). `a_close_checkpoint_cancels_a_running_turn_without_restarting_the_worker` 1 passed (existing test); `worker_upgrade_defers_a_busy_turn_and_keeps_steering_on_the_same_connection` 1 passed (extended pending barrier); `a_deferred_routine_checkpoint_leaves_no_stage_on_its_target` 1 passed (extended settling reason). `worker_facts_match_the_published_state` 1 passed. Clippy -D warnings passed on the four main packages and all other packages whose fixtures changed. `incompatible_schema_is_rejected_before_restore_mutates_target` 1 passed.

The live failure, from the daemon tracing log of 2026-12-03:

    16:45:56.850Z INFO Restart selected in-place checkpoint and restore session_id=5992a212…
    16:45:57.004Z WARN lifecycle operation failed kind=Restart … error=checkpoint and seal session for Restart: … relay 2.80.0 could not perform submit: relay rejected request (InvalidState): Resolve uncertain steering delivery before checkpointing or moving this session


## Interfaces and Dependencies

`BeginCheckpoint` gains `preserves_uncertain_steering: bool` (serde default false, omitted when false); a new protocol version gates the controller setting it. The worker must reject an Unconfirmed hold for old-shaped requests, including a Pending steer that becomes Unconfirmed after admission.

In mj-core/src/activity.rs, `CheckpointWait` gains `SteeringSettling`. In mj-core/src/archive.rs:

    pub const ARCHIVE_SCHEMA_VERSION_UNCERTAIN_STEERING: u32 = 18;

    #[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
    #[serde(deny_unknown_fields)]
    pub struct CanonicalUncertainSteering {
        pub command_id: String,
        pub active_prompt_id: String,
        pub queued_prompt_id: String,
        pub message: Option<String>,
    }

`CanonicalSessionSnapshot` and `mj_core::relay::RestoredRelaySeed` each gain `uncertain_steering: Option<CanonicalUncertainSteering>`, with serde default and skip-if-none. No new crates or dependencies.
