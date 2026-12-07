# Give the native conversation identity one owner at a time

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.

Tracking issue: BrokkAi/mjolnir#1767. The first part of this work shipped in commit 6d2c692 ("Adopt the worker's native identity on restart and checkpoint"); this plan finishes it. Related: #1768 (`mj prompt /clear` hangs) and #1770 (a lost relay journal resumes a possibly stale ID), which this plan does not fix.

## Purpose / Big Picture

Every Mjolnir session runs a coding agent (the "harness", such as Claude Code, Codex or Antigravity). The harness keeps its own conversation under an identifier we call the native session ID. When a user clears context with `/clear`, or when Codex replaces a thread that was never used, the harness starts a new conversation with a new native session ID. Mjolnir records that ID in two places that drift apart:
- the worker's relay journal, which is current;
- the daemon's `sessions.native_session_id` database column (called "the row" below), which is only rewritten at lifecycle points.

Code that trusts the row while the conversation has moved on makes wrong decisions. In #1767 this left three live sessions permanently unreachable after an upgrade; commit 6d2c692 fixed that path.

After this plan, two more things work that do not today. First, a parked sub-agent that ran `/clear` and is then moved carries over or discards the right conversation. Second, the session wiki and the resume and import candidate lists recognize both a session's pre-clear and post-clear conversations as belonging to that session.

To see it: in an isolated instance, start a session and run `/clear`, then complete a turn. Neither conversation should appear as an importable candidate for that session.

Repair after `/clear` with lost harness files is out of scope; see the Decision Log. Today it fails visibly with "missing native history", and that stays.

## Progress

- [x] (2026-12-05 17:00Z) Diagnosis, first fix (6d2c692) pushed as 67f82f06d; reader audit and reconnaissance complete.
- [x] (2026-12-05 18:30Z) Plan reviewed for simplicity and robustness; revised.
- [x] (2026-12-05 20:30Z) The identity-revision milestones (side table and trigger, manifest revision, repair) were dropped after review found the design unsound; see the Decision Log. The uncommitted milestone 1 store diff was discarded.
- [x] (2026-12-05 21:30Z) First cut: park records the worker's ID; dedup and the wiki used the union of the row and the live worker's ID (f2c6f3e28). Review found the union loses the pre-clear conversation once park rewrites the row.
- [x] (2026-12-05 22:30Z) Replaced the live-ID union with a log of native conversations (`session_native_conversations`), first written by the daemon as it observed projections and by a trigger on row overwrites (72c8f41eb, 5a84c78c1).
- [x] (2026-12-05) After review round 3, the operator chose the trigger as the log's only writer; the daemon-side observation was removed (b20db6144).
- [x] (2026-12-05) Rounds 4-8: resume candidates read the records before one statement over the rows and the log (cfe4b5ad0); the trigger fires on harness or ID changes (3cfa9ca20); the wiki resolves one owner per native ID, current holder first (953d3869a), then the latest former holder by `released_seq` (0bc908309). Pushed to master as 706af9f11.

## Surprises & Discoveries

- Observation: an ordering of backups against handoffs based on the daemon's write order needs a global invariant: no write that changes the row may happen while a worker it supersedes can still answer `PrepareSync`. Two existing handoffs violate it.
  - An in-place Move without native continuity (cross-harness) retains the relay. The daemon writes the row after the reload reply, and the old harness's `native_use_evidence` remains in cuts until the new harness opens, or until a worker that failed after commit exits. The reload also commits through two paths: the `pending-reload.json` rename before the relay phase write (`mj-worker/src/worker_runtime/reload_commit.rs:138`) and startup reconciliation (`mj-worker/src/relay/commands.rs:1056-1064`).
  - A parked Move without continuity writes the destination row before it starts the worker (`mj-controller/src/controller/subagent_park.rs:666-678`). The new worker serves `PrepareSync` from the old journal before its harness opens.
- Observation: anchoring a backup to the conversation its harness incarnation opened with also fails. `SessionOpened` is not a daemon handoff boundary: a worker-local reopen after an OpenCode login change (`mj-worker/src/acp/session.rs:1166-1175`) or a failed second clear (`mj-worker/src/acp.rs:765-778`) records a new open without any row write. `NativeSessionUseEvidence` also denies unknown fields across journals, seeds and archives (`mj-core/src/relay/snapshot.rs:2095-2103`), so extending it is a format break.
- Observation: a successful same-target Move without continuity leaves the row NULL until a later lifecycle write (`mj-controller/src/controller/move_session.rs:1136-1137`). A surviving journal after a committed cross-harness reload still names the source harness's ID, because the dead-root inspector returns the raw snapshot ID (`mj-worker/src/relay/inspect.rs:184`).
- Observation: a parked sub-agent has no worker, so the Move sites that read its native ID (`move_session.rs` parked branch) can only read the row. Park holds the worker's reserved snapshot (`subagent_park.rs:244`) just before stopping the worker (`:258`), but saves a clone of the stored record (`:267-273`).

## Decision Log

- Decision: while a worker exists, its relay journal owns the native session ID. The row holds the identity as of the last lifecycle handoff and is never a live copy.
  Rationale: the worker changes conversations without the daemon (clear, unused-thread replacement) and must keep working while no daemon is attached. A live copy in the row would need a durable fence against late snapshots. It would also break readers that use the row as a lifecycle change detector: `mj-store/src/recovery_gate.rs:18`, the Move fingerprint and queue replay in `mj-controller/src/controller/move_session.rs`, and startup delivery in `mj-daemon/src/daemon/state.rs`. A plain `/clear` would make queued work look superseded.
  Date/Author: 2026-12-05, parent session of #1767. The operator approved landing 6d2c692 first and planning the rest.
- Decision: drop repair after `/clear` (restoring a backup whose conversation differs from the row) entirely, with no follow-up issue. This supersedes the earlier decisions to add a trigger-maintained identity revision, record it in mirror manifests, and have repair decide the identity from it or from a surviving journal.
  Rationale: both ordering schemes tried proved unsound (see Surprises): the admission-time revision and an "opened as" lineage on the evidence. The only sound design found was a daemon-issued per-handoff token, stamped by the worker on every backup. It spans a migration, the launch and reload protocol, and the journal format, and it is out of proportion to a rare case that today fails visibly rather than losing data. The operator chose to drop it.
  Date/Author: 2026-12-05, parent, after two advisor reviews; operator decision.
- Decision: park records the worker's native ID from the snapshot it already holds, so the parked Move sites keep reading the row.
  Rationale: park is a lifecycle handoff with the worker's own snapshot in hand. Recording it there fixes the parked Move without a second lookup.
  Date/Author: 2026-12-05, parent.
- Decision: candidate dedup and the session wiki recognize a conversation as the session's when it equals the row's ID or any entry in `session_native_conversations`. That log holds every value the row has ever held, and a SQLite trigger on `native_session_id` overwrites is its only writer. This supersedes, in turn, a union of the row with the live worker's ID and a daemon-side writer that logged each ID the relay projection reported.
  Rationale: a session owns every conversation it has been in. The live-ID union lost the pre-clear conversation once park rewrote the row. Three review rounds then found gaps in the daemon-side writer: detached writes lost on exit, no retry, a window before the write landed, views coalesced in bursts, and the harness kind lost across a Move. A trigger writes in the same transaction as every row change, by any daemon version, so the whole class goes away. The trigger guards with `WHERE NOT EXISTS`, not `INSERT OR IGNORE`, because a firing upsert's ABORT policy overrides the trigger's conflict clause (reproduced with SQLite 3.46.1). Stated limitation: a running session's current post-clear conversation is recognized only from its next lifecycle handoff (a checkpoint, park, restart adoption or Move), as before this work. For local managed worktrees, the R10-3 checkout rule already keeps it out of the import list in the meantime.
  Date/Author: 2026-12-05, parent; the operator chose this option after review round 3.
- Decision: `/clear` starts over from the agent's perspective; it does not remove anything from the index. A session keeps owning every conversation it has been in, for history lookups as well as for hiding duplicates. The session wiki resolves one owner per native ID: a current claim (a row's `native_session_id`) beats any logged claim. All of its ownership maps (child IDs, child pointers, native-to-session) derive from that single resolution.
  Rationale: the operator's rule, given after review round 6. That round found a logged claim and a re-imported current claim colliding in separately built maps. Earlier rounds 4 and 5 found the current row and the log mixed at separate read moments. Resolving ownership once removes the collision class, and keeps pre-clear conversations attributed to their session rather than hiding them from lookups.
  Date/Author: 2026-12-05, operator rule; parent design.
- Decision: do not rename `SessionRecord.native_session_id`; add a doc comment on the field instead.
  Rationale: the rename touches about 350 references in a tree many people edit, and it conflicts with the wire name. A comment stating "identity as of the last lifecycle handoff; while a worker runs, its relay journal owns the current ID" does the job.
  Date/Author: 2026-12-05, parent.

## Outcomes & Retrospective

Delivered: 6d2c692 (restart and checkpoint adopt the worker's identity), plus milestone 4 (706af9f11). Park records the worker's ID. Migration 183 adds `session_native_conversations`, whose only writer is a SQLite trigger that logs every identity a row is overwritten from, ordered by `released_seq`. Candidate dedup and the session wiki treat a conversation as the session's when it is the row's ID or a logged one, so a `/clear` removes nothing from the index. Repair after `/clear` was dropped by operator decision.

Declined in review, with reasons recorded in the review log:
- an intermediate conversation lost between two clears before any handoff;
- a brief window in which a wiki read misses an identity a park has just committed;
- lookup by an earlier native ID opening the session's Mjolnir history;
- native-ID lookups lost when a session is archived. These last two match how lookup already treats a session's current ID.

Stated limitation: a running session's current post-clear conversation is recognized from its next lifecycle handoff.

Lessons:
- Ordering facts produced by two processes needs a fence token issued at the handoff; neither the daemon's write order nor the worker's local open events can stand in for one.
- A best-effort observer feeding a durable fact attracted a stream of loss and timing findings. A single writer inside the same transaction as the source change removed that whole class.
- Readers that mix current and historical claims need one place that resolves ownership.

## Context and Orientation

The daemon (`mj daemon-run`, crates `mj-daemon` over `mj-controller`) is Mjolnir's control plane. It owns the SQLite store (crate `mj-store`) and lifecycle operations such as restart, suspend, resume, park and Move. A worker (crate `mj-worker`, Cargo package `brokk-mj-worker-runtime`) runs one session's harness and keeps a durable relay journal in `relay.db` under the worker root. The relay journal records harness events, including `SessionOpened` and `ContextCleared`, which carry the native session ID.

The daemon's view of a live worker is the relay projection: `snapshot.operational.native_session_id` on a `ManagedSessionSnapshot`. It is reachable through `ManagedSessionConnection::operational()` and `snapshot()` (`mj-session-runtime/src/session_manager/standalone.rs`) and published by the session actor through `ManagedSessionView` (`mj-session-runtime/src/session_manager/actor.rs`).

## Plan of Work

In park (`mj-controller/src/controller/subagent_park.rs:244-273`), record `snapshot.operational.native_session_id` from the reserved snapshot into the record before saving, so the row holds the worker's ID at the handoff. The parked Move sites in `move_session.rs` then read the row correctly and are not changed.

Add a compatible migration creating `session_native_conversations(session_id, harness_kind, native_session_id)` (primary key on all three, cascading on session delete), backfilled from the row. The migration also adds a trigger, fired after `native_session_id` changes, that logs the replaced value under its old harness with `WHERE NOT EXISTS`; it is the log's only writer. For candidate dedup (`mj-daemon/src/daemon/views.rs` `adopted_native_sessions`, which the TUI consumes) and the session wiki's ownership snapshot (`mj-sessionwiki/src/sessionwiki/top_level.rs`), treat a native conversation as belonging to a session if it equals the row's ID or any logged one. Do not change what the existing `native_session_id` field means.

Add a doc comment on `SessionRecord.native_session_id` in `mj-core`. It should say that the field is the identity as of the last lifecycle handoff, and that while a worker runs, its relay journal owns the current ID.

## Concrete Steps

Work from the repository root. Build and test with the dev profile through `mbx` (in place of `cargo`). Run every test outside the restricted sandbox, and check that each filtered run executes at least one test.

    mbx test -p brokk-mj-controller subagent_park
    mbx test -p brokk-mj-daemon <dedup filter>
    mbx test -p brokk-mj-tui <resume filter>
    mbx test -p brokk-mj-sessionwiki <wiki filter>
    mbx clippy -p <touched crates> --all-targets -- -D warnings
    cargo fmt --all --check

If a shared API projection gains a field, also run the changed crates' `--lib` suites and, from `tests/e2e/web`, `node --test *.unit.test.mjs` and `npx playwright test --project deterministic`.

## Validation and Acceptance

Two conditions must hold. In an isolated instance after a `/clear`, neither the pre-clear nor the post-clear conversation appears as an importable candidate for that session. A parked sub-agent that ran `/clear` before being parked is moved with its post-clear conversation. Extend the existing park and Move tests in `mj-controller` that cover the native prior, and the existing dedup and wiki tests, rather than adding a new family.

## Idempotence and Recovery

Park's write happens in the same save it already performs, so a retried park records the same ID. Test only against isolated `MJ_CONFIG_DIR`/`MJ_DATA_DIR` or a named `--instance`.

## Artifacts and Notes

The #1767 incident log line that motivated this work:

    WARN mj_daemon::worker_upgrade: background worker upgrade failed session_id=30d8cd04… error=replacement worker opened native session ca7f742c-…, expected 60c3c22e-…

The reader audit that classifies every reader of the row is in the #1767 issue comment "Fix status and remaining work".

## Interfaces and Dependencies

No new crates or dependencies. One compatible migration adds `session_native_conversations`; no wire or persisted format changes otherwise.

## Revision note

2026-12-05: revised after a review focused on simplicity and robustness. The explicit same-ID bump was dropped, repair was changed to decide once, and the dedup union and the doc comment replaced a rename.

2026-12-05, later: the identity-revision design and repair after `/clear` were removed. Implementing milestone 2 surfaced handoffs that break its ordering invariant, and an advisor found that the lineage alternative breaks too (see Surprises). The operator chose to drop repair with no follow-up issue. The plan now covers park, dedup, the session wiki and the doc comment only.

2026-12-05, after review round 1 of milestone 4: the row-plus-live-ID union was replaced by a durable log of observed native conversations, because the union lost the pre-clear conversation once park rewrote the row. The log also removed the live-ID plumbing through the TUI, the dashboard and the wiki.

2026-12-05, after review round 3 of milestone 4: the daemon-side observation writer was removed and the SQLite trigger became the log's only writer, by operator choice. The trigger's insert guards with NOT EXISTS because an upsert overrides OR IGNORE inside triggers.

2026-12-05, after review round 6 of milestone 4: added the operator's rule that a clear does not remove anything from the index, and resolved one owner per native ID in the session wiki, with current claims beating logged ones.
