# Give the native conversation identity one owner at a time

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.

Tracking issue: BrokkAi/mjolnir#1767. The first part of this work shipped in commit 6d2c692 ("Adopt the worker's native identity on restart and checkpoint"); this plan finishes it. Related: #1768 (`mj prompt /clear` hangs) and #1770 (a lost relay journal resumes a possibly stale ID), which this plan does not fix.

## Purpose / Big Picture

Every Mjolnir session runs a coding agent (the "harness", such as Claude Code, Codex or Antigravity) that keeps its own conversation under an identifier we call the native session ID. When a user clears context with `/clear`, or when Codex replaces a thread that was never used, the harness starts a new conversation with a new native session ID. Mjolnir records that ID in two places that drift apart: the worker's relay journal, which is current, and the daemon's `sessions.native_session_id` database column (called "the row" below), which is only rewritten at lifecycle points. Code that trusts the row while the conversation has moved on makes wrong decisions. In #1767 this left three live sessions permanently unreachable after an upgrade; commit 6d2c692 fixed that path.

After this plan, three more things work that do not today. First, when a session's worker and its harness files are lost and the user resumes it, Mjolnir restores the newest verified backup of the conversation the user was actually in, even if they ran `/clear` since the row was last written, instead of failing with "missing native history". It still refuses to restore a backup that is older than the conversation on record. Second, a parked sub-agent that is moved carries over or discards the right conversation. Third, the session wiki and the resume and import candidate lists recognize a session's post-clear conversation as belonging to that session.

To see it: in an isolated instance, start a session, run `/clear`, complete a turn, let a backup publish, kill the worker and delete its harness profile directory and relay journal, then run `mj resume`. Today this ends in a missing-history error; afterwards the session resumes in the post-clear conversation.

## Progress

- [x] (2026-12-05 17:00Z) Diagnosis, first fix (6d2c692) pushed as 67f82f06d; reader audit and reconnaissance complete.
- [x] (2026-12-05 18:30Z) Plan reviewed for simplicity and robustness; revised (see the note at the bottom).
- [ ] Milestone 1: identity revision side table and trigger; compatibility test that runs the real upsert.
- [ ] Milestone 2: capture records the revision in force at admission; ordering test with `live_sync_build_before_publish`.
- [ ] Milestone 3: repair decides the identity once, writes the row, and restores from it; repair tests and two end-to-end variants.
- [ ] Milestone 4: park records the worker's ID; candidate dedup and the session wiki use the union of the row and the live ID.

## Surprises & Discoveries

- Observation: the generic session save rewrites `native_session_id` on every save, even when unchanged.
  Evidence: `mj-store/src/database/state_io.rs:752-771,802-810` is an `INSERT ... ON CONFLICT(session_id) DO UPDATE` that assigns `native_session_id = excluded.native_session_id`. The trigger must compare old and new values, or it would fire on every metadata save.
- Observation: no runtime code writes `sessions` with `INSERT OR REPLACE`, which would delete and reinsert the row. Only historical import and migration SQL inserts sessions.
- Observation: mirror publication and in-place worker replacement are excluded by different mechanisms (a project-memory sync guard versus a worker lifecycle permit), so neither the SQLite write order nor the mirror generation number says whether a backup was captured before or after a handoff.
  Evidence: `mj-session-runtime/src/session_manager/live_sync_run.rs:180-234` picks the generation before asking the worker for a cut and `:319-375` publishes later; `mj-controller/src/controller/worker_restart.rs:469-477` adopts under a different owner.
- Observation: an explicit "same-ID new-worker" bump has no correct home. The shared `save_resumed_session_in_environment_to` (`mj-store/src/database/sessions.rs:1210-1218`) has eleven callers, including Move bookkeeping before the destination starts (`move_session.rs:5017`) and rollback with a live source worker (`:5195`). Several fresh-journal starts (store-only reconstruction in `repair.rs:1173-1179,2267-2375`, container replacement in `container_upgrade.rs:117-136`) never pass through an adoption site at all.
- Observation: a parked sub-agent has no worker, so the Move sites that read its native ID (`move_session.rs:4106-4114,4206-4213`, inside the `in_place && Parked` branch at `:4190`) can only read the row. Park holds the worker's reserved snapshot (`subagent_park.rs:244`) just before stopping the worker (`:258`), but saves a clone of the stored record (`:267-273`).
- Observation: the `session_incarnations` table this plan first cited as a trigger precedent was dropped in migration 65 (`schema.rs:1718-1721`). Its migration 63 was classified breaking for a semantic reason (older executors do not fence against the incarnation), not because of the triggers.

## Decision Log

- Decision: while a worker exists, its relay journal owns the native session ID. The row holds the identity as of the last lifecycle handoff and is never a live copy.
  Rationale: the worker changes conversations without the daemon (clear, unused-thread replacement) and must keep working while no daemon is attached. A live copy in the row would need a durable fence against late snapshots. It would also break readers that use the row as a lifecycle change detector (`mj-store/src/recovery_gate.rs:18`, Move fingerprint and queue replay at `mj-controller/src/controller/move_session.rs:1747,5259`, startup delivery at `mj-daemon/src/daemon/state.rs:634`): a plain `/clear` would make queued work look superseded.
  Date/Author: 2026-12-05, parent session of #1767. The operator approved landing 6d2c692 first and planning the rest.
- Decision: order backups against handoffs with a durable per-session "identity revision" that counts changes of the row's value. It lives in a side table and is advanced only by a SQLite trigger. Nothing else ever advances it.
  Rationale: what repair must know is "has the row's identity been rewritten since this backup was admitted?" A trigger answers that for every writer, of any daemon version, with one mechanism. An earlier draft also bumped explicitly on same-ID new-worker handoffs. Review showed that has no correct call site (see Surprises), fires without a new worker (each extra bump would bring back the #1767 refusal), and protects no case. In-place restart keeps the journal, so a same-ID adoption implies the backup's evidence already equals the row. Resume and Move seed from the final capture and write the row from its evidence, so either the IDs match or the trigger fires. The one remaining case, a lost journal with a surviving harness home, is a wrong launch ID rather than a stale backup, and is filed as #1770.
  Date/Author: 2026-12-05, parent, after the plan review.
- Decision: classify the migration as compatible, with no residual gap.
  Rationale: older daemons never read the side table, and the trigger advances it for their writes exactly as for ours. A mirror published by an older daemon has no revision in its manifest and is treated as legacy (the conservative equality check), which is safe. The live trigger precedent is the observer triggers in `mj-store/src/database/committed.rs:27-125`, which ignore tables they do not list.
  Date/Author: 2026-12-05, parent.
- Decision: repair makes the identity decision once and writes it to the row (and the in-memory record) right after proving the worker dead. Staging and launch then read the row unchanged.
  Rationale: one decision point, no "chosen ID" threaded through calls, and a retry after a crash re-derives the same answer because the row then equals the evidence.
  Date/Author: 2026-12-05, parent.
- Decision: when a relay journal survives, repair uses the journal's ID as the identity, because the journal is the owner. It accepts a backup only if the backup's evidence names that ID; otherwise it refuses with the existing missing-history message. The revision rule applies only when no journal survives.
  Rationale: a surviving journal that names a newer conversation (a second `/clear` after the last backup) is the most current fact. Restoring the backup's older conversation under it would make the worker try to load a conversation whose files are gone, or silently revert. This keeps today's visible refusal for that case.
  Date/Author: 2026-12-05, parent.
- Decision: park records the worker's native ID from the snapshot it already holds, so the parked Move sites keep reading the row.
  Rationale: park is a lifecycle handoff with the worker's own snapshot in hand. Recording it there fixes the parked Move without a second lookup.
  Date/Author: 2026-12-05, parent.
- Decision: candidate dedup and the session wiki use the union of the row's ID and the live worker's ID; they do not replace one with the other.
  Rationale: both the pre-clear and the post-clear conversations belong to the session. Replacing the row with the live ID would leak the pre-clear conversation into the import list instead.
  Date/Author: 2026-12-05, parent.
- Decision: do not rename `SessionRecord.native_session_id`; add a doc comment on the field instead.
  Rationale: the rename touches about 350 references in a tree many people edit, and it conflicts with the wire name. A comment stating "identity as of the last lifecycle handoff; while a worker runs, its relay journal owns the current ID" does the job.
  Date/Author: 2026-12-05, parent.

## Outcomes & Retrospective

Nothing yet beyond the first fix.

## Context and Orientation

Terms used in this plan:

The daemon (`mj daemon-run`, crates `mj-daemon` over `mj-controller`) is Mjolnir's control plane. It owns the SQLite store (crate `mj-store`, schema in `mj-store/src/database/schema.rs`) and lifecycle operations such as restart, suspend, resume, park and Move. A worker (crate `mj-worker`, Cargo package `brokk-mj-worker-runtime`) runs one session's harness and keeps a durable relay journal in `relay.db` under the worker root. The relay journal records harness events, including `SessionOpened` and `ContextCleared`, which carry the native session ID. `select_resume_session` in `mj-worker/src/worker_runtime/unix/dispatch.rs:2559-2574` picks which conversation to resume: the journal's ID if it has one, otherwise the `native_session_id` from the worker's launch configuration (`launch.json`, which the daemon fills from the row). On restore, a current journal always wins over the seed (`mj-checkpoint/src/checkpoint/restore.rs:427-444`).

The daemon's view of a live worker is the relay projection: `snapshot.operational.native_session_id` on a `ManagedSessionSnapshot`. It is reachable through `ManagedSessionConnection::operational()` and `snapshot()` (`mj-session-runtime/src/session_manager/standalone.rs:1025-1041`) and published by the session actor through `ManagedSessionView` (`mj-session-runtime/src/session_manager/actor.rs:831-875`).

A mirror is a continuously refreshed backup of a session. The worker takes a consistent cut, the daemon materializes it, and `database::publish_generation` records it in `session_mirrors` with a generation number and the serialized mirror manifest (`mj_checkpoint::mirror::Manifest`, `mj-checkpoint/src/mirror.rs:10-33`). The cut includes `native_use_evidence` (type `NativeSessionUseEvidence`, `mj-core/src/relay/snapshot.rs:2095-2103`), the native ID the worker held at the cut. Since 6d2c692, archives synthesized from a mirror take their `native_session_id` from that evidence (`mj-controller/src/controller/checkpoint/mirror_source.rs:143-155,288-300`), falling back to the row only for workers too old to record evidence. "Capture admission" means the moment a sync reads the previously published generation and chooses the next one, before it asks the worker for a cut (`live_sync_run.rs:180-194`, with `PrepareSync` at `:225-228`).

Repair is `recover_missing_parent_data` in `mj-controller/src/controller/resume/repair.rs`. It runs when a session's worker is dead and its harness files are missing. It selects the newest verified restore source (`select_restore_source`) and builds an archive from it (`:1195-1200`). Today it refuses, persisting a missing-history error, if the row's ID differs from the archive's (`:1204-1215`). That check exists to stop a silent revert to an older conversation. Example: a backup captured with conversation A, then a clear to B, then a restart that writes the row as B, then the worker dies before the next backup; restoring the A backup would silently lose B. But a clear does not write the row, so the check also refuses the good case: the backup holds B, the row still says A, and B is newer. Nothing durable says which of the two is newer; this plan adds that.

## Plan of Work

Milestone 1 adds the identity revision. Add a compatible migration at the next schema revision (see `mj-store/src/database.rs:34-43` for `SCHEMA_VERSION`, and the pattern in `schema.rs`: an `if version < N` block run in the migration transaction, with a comment classifying it as compatible and giving the reason from the Decision Log). It creates `session_native_identity_revisions(session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE, revision INTEGER NOT NULL) STRICT` and backfills one row with revision 0 for every existing session; the sessions table is small, not one of the large blob tables. It adds two triggers. `AFTER INSERT ON sessions` inserts revision 0 for the new session (`INSERT OR IGNORE`). `AFTER UPDATE OF native_session_id ON sessions WHEN OLD.native_session_id IS NOT NEW.native_session_id` increments that session's revision, inserting it if missing. `IS NOT` is SQLite's null-safe inequality, so setting NULL or changing the value both count, and the generic save's unchanged rewrite does not. Do not raise the compatibility floor. In `mj-store`, add one reader, `pub fn native_identity_revision(session_id: &str) -> Result<u64>`. No Rust code ever writes the revision.

Milestone 2 makes a backup record the revision it was admitted under. In `mj-session-runtime/src/session_manager/live_sync_run.rs`, the blocking store call at `:180-184` that loads the published generation also reads the revision, in the same read transaction; add a store function that returns both. Thread the value through the build into a new field on `mj_checkpoint::mirror::Manifest`: `#[serde(default)] pub native_identity_revision: Option<u64>`, documented as "the session's identity revision when this capture was admitted, before the worker's cut; None for legacy manifests and for manifests written by older daemons". It is serialized into `manifest.json` at `:338-347` and published as part of `manifest_json`. Never sample it at publication: a capture admitted before a row rewrite and published after it must carry the older revision.

The guarantee rests on one invariant, which this milestone must state in a comment at the admission read: no write that changes the row may happen while a worker it supersedes can still answer `PrepareSync`. Review traced adoption, parked Move destination and create retry (all after the old worker is dead), writes under the sync slot (`resume.rs:3311-3316`, `resume/in_place.rs:150-154`), and writes for a worker that carries on (checkpoint finish, connect). It found the invariant holding, and the only mislabel possible is the safe one: a new worker's cut carrying the old revision. Same-target reload and container replacement (`container_upgrade.rs:117-136`) were not traced to the end; trace them in this milestone and record the result in Surprises & Discoveries.

Milestone 3 changes repair. In `recover_missing_parent_data`, right after the dead-worker proof (`repair.rs:1217-1223`), decide the identity once:

If a relay journal survives for the session, its native ID is the identity. The backup is acceptable only if its archive ID equals it; otherwise refuse with the existing missing-history message. Read the dead worker's journal with the existing read-only inspector: `hel worker inspect-root --root <root> --mode summary` (`mj-worker/src/relay/inspect.rs:30-76`). It reads a stopped root without modifying it and returns `present` and `native_session_id`. Add a daemon-side wrapper beside `inspect_worker_receipts` (`mj-worker-staging/src/worker_binary/process.rs:140-160`), which runs the `receipt-check` mode of the same command with the root's own worker or the daemon's staged control worker. Handle three cases. A summary with `present: true` and a null `native_session_id` counts as no journal, because the worker falls back to the launch ID in that state; an older worker binary that omits the field reads the same way. Exit code 42 (root in use) means the worker is not dead: fail with the existing "may be live" retry message (`repair.rs:1221-1223`) and decide nothing. Any other failure is an error and decides nothing.

If no journal survives and the source is `RestoreSource::Mirror(generation)` whose manifest carries `native_identity_revision` equal to the store's current revision and whose evidence names an ID, that ID is the identity, even when it differs from the row. Equal revisions mean the row has not been rewritten since the capture was admitted, so the backup reflects the newest history any worker recorded.

In every other case (a legacy archive, a legacy manifest, no evidence, or a stale revision), keep today's rule: the row's ID must equal the archive's.

When the decided identity differs from the row, write it to the in-memory record and the store immediately (the trigger advances the revision). Then delete the `is_none()`-only adoption at `:1378-1386`. Staging (`:1342-1354`) and the launch configuration (`:1055-1073`, filled from the record by `mj-worker-staging/src/worker_binary/launch.rs:597`) then read the row unchanged and need no new parameter. Preserve the existing behavior when the archive has no native payload.

Milestone 4 fixes the remaining readers. In park (`mj-controller/src/controller/subagent_park.rs:244-273`), record `snapshot.operational.native_session_id` from the reserved snapshot into the record before saving, so the row holds the worker's ID at the handoff. The parked Move sites (`move_session.rs:4106-4114,4206-4213`) then read the row correctly and are not changed. For candidate dedup in `mj-daemon/src/daemon/views.rs:404-417` and `mj-tui/src/resume.rs:805-816`, and for the session wiki maps in `mj-sessionwiki/src/sessionwiki/top_level.rs:58-89`, treat a native conversation as belonging to a session if it equals either the row's ID or the live worker's ID. The live ID comes from the session actor's relay projection when a worker is connected. If the TUI or the wiki only receives session records, pass them the live ID alongside, through the existing API projection or wiki input, as an additional optional field. Do not change what the existing `native_session_id` field means. Add a doc comment on `SessionRecord.native_session_id` in `mj-core` stating that it is the identity as of the last lifecycle handoff, and that while a worker runs its relay journal owns the current ID.

## Concrete Steps

Work from the repository root on the current branch (`master`); do not create branches. Build and test with the dev profile. Run every `cargo test` outside the restricted sandbox. Check that each filtered run executes at least one test, because Cargo reports success when a filter matches nothing.

    cargo test -p brokk-mj-store native_identity_revision
    cargo test -p brokk-mj-session-runtime live_sync
    cargo test -p brokk-mj-controller recover_missing_parent
    cargo test -p brokk-mj-controller subagent_park
    cargo clippy -p brokk-mj-store -p brokk-mj-session-runtime -p brokk-mj-controller -p brokk-mj-daemon --all-targets -- -D warnings
    cargo fmt --all --check

If milestone 4 adds a field to a shared API projection, also run the changed crates' `--lib` suites and, from `tests/e2e/web`, `node --test *.unit.test.mjs` and `npx playwright test --project deterministic`.

The end-to-end scenarios live in `tests/e2e/live_checkpoint_restore.py`. Run them against a built CLI and a musl worker in a named isolated instance, never the default instance, the same way the `originless-clear-restart` scenario runs (see its invocation near the `--scenario` choices). Stop the instance daemon afterwards and verify its PID exited.

## Validation and Acceptance

Milestone 1 is accepted when a store test proves compatibility using the real write SQL, not hand-written SQL. Run the generic save from `state_io.rs:752-810` exactly as an older daemon would (it knows nothing about the side table), once rewriting the same ID and once changing it. Also run a specific-column `UPDATE` that sets NULL, and insert a new session. Assert that the revision advanced exactly on the two value changes, did not move on the unchanged rewrite, and that the inserted session has revision 0. No existing test shows `ON CONFLICT DO UPDATE` firing an `UPDATE OF` trigger, so this test is the proof. Put it beside `compatible_migration_preserves_new_data_through_existing_session_writes` in `mj-store/src/database/tests.rs`.

Milestone 2 is accepted by an ordering test that uses the existing pause hook `live_sync_build_before_publish` (`live_sync_run.rs:349`). Admit a capture while the row is A at revision r, pause it after the build, write the row to B (the revision becomes r+1), then let it publish. The published manifest must say r. Repair must then not let that backup override the row. The test reopens the store before running repair, so the decision rests only on durable data. A second assertion: a manifest without the field (as an older daemon writes it) takes the conservative equality path.

Milestone 3 is accepted by repair tests extending `mirror_restore_native_repair_resynthesizes_after_failure` (`mj-controller/src/controller/resume/repair.rs:496-570`). In the first, the row is A, the mirror's evidence is B, its revision is current, and no journal survives: repair restores, the row and the launch configuration both name B, and the restored worker opens B. In the second, the revision is stale: repair refuses with the existing missing-history message and keeps every file. In the third, a journal survives naming C while the mirror names B: repair refuses. The test's fake executor answers the `inspect-root --mode summary` command with that journal ID.

Two end-to-end variants in `tests/e2e/live_checkpoint_restore.py` also gate this milestone. `clear-then-repair` starts a session, runs `/clear` (send it through the asynchronous prompt API; `mj prompt /clear` hangs, #1768), completes one turn in the new conversation, and waits for a published mirror. It then stops the worker, deletes its harness profile directory and its relay journal artifacts, runs `mj resume`, and asserts that the session runs and the worker reports the post-clear native ID. Before this change it fails with "missing native history". `clear-then-repair-journal` deletes only the harness profile directory, so the journal survives and names the post-clear ID that the mirror also holds; it must resume in the post-clear conversation.

Milestone 4 is accepted when, in the isolated instance after a `/clear`, neither the pre-clear nor the post-clear conversation appears as an importable candidate for that session, and a parked sub-agent that ran `/clear` before being parked is moved with its post-clear conversation. Extend the existing park and Move tests in `mj-controller` that cover the native prior, rather than adding a new family.

## Idempotence and Recovery

The migration uses `CREATE TABLE IF NOT EXISTS`, `CREATE TRIGGER IF NOT EXISTS` and `INSERT OR IGNORE`, and runs inside the migration transaction, so a failed attempt rolls back and a retry is safe. Never edit an already-applied migration; a later correction gets a new revision. Test only against isolated `MJ_CONFIG_DIR`/`MJ_DATA_DIR` or a named `--instance`. Repair is guarded by the existing liveness probe (the worker must be proved dead before recovery). Because repair writes its decision to the row before restoring, a retry after a crash sees the row equal to the backup's ID and takes the equality path to the same result.

## Artifacts and Notes

The #1767 incident log line that motivated this work:

    WARN mj_daemon::worker_upgrade: background worker upgrade failed session_id=30d8cd04… error=replacement worker opened native session ca7f742c-…, expected 60c3c22e-…

The reader audit that classifies every reader of the row is in the #1767 issue comment "Fix status and remaining work".

## Interfaces and Dependencies

In `mj-store` (database module next to the other session readers):

    pub fn native_identity_revision(session_id: &str) -> Result<u64>;
    pub fn load_published_generation_with_identity_revision(session_id: &str)
        -> Result<(Option<PublishedGeneration>, u64)>;   // one read transaction

Only the trigger writes `session_native_identity_revisions`.

In `mj-checkpoint/src/mirror.rs`, `Manifest` gains:

    #[serde(default)]
    pub native_identity_revision: Option<u64>,

No new crates or dependencies.

## Revision note

2026-12-05: revised after a review focused on simplicity and robustness. The explicit same-ID bump and its store helper were dropped; the trigger is the only writer, which also removes the old-daemon residual gap. Repair now writes its decision to the row once at the decision point, and uses a surviving journal as the identity. The parked Move fix moved to park recording the worker's snapshot ID. Dedup and the session wiki use a union. The field rename milestone was replaced by a doc comment. The trigger precedent was corrected, and the compatibility test must run the real upsert. #1770 was filed for the lost-journal launch case. A follow-up note from the same reviewer named the existing read-only journal inspector for the surviving-journal rule and its three edge cases; milestone 3 now specifies them.
