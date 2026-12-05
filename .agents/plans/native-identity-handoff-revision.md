# Give the native conversation identity one owner at a time

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.

Tracking issue: BrokkAi/mjolnir#1767. The first part of this work shipped in commit 6d2c692 ("Adopt the worker's native identity on restart and checkpoint"); this plan finishes it.

## Purpose / Big Picture

Every Mjolnir session runs a coding agent (the "harness", such as Claude Code, Codex or Antigravity) that keeps its own conversation under an identifier we call the native session ID. When a user clears context with `/clear`, or when Codex replaces a thread that was never used, the harness starts a new conversation with a new native session ID. Mjolnir records that ID in two places that drift apart: the worker's relay journal, which is current, and the daemon's `sessions.native_session_id` database column (called "the row" below), which is only rewritten at a few lifecycle points. Code that trusts the row while the conversation has moved on makes wrong decisions. In #1767 this left three live sessions permanently unreachable after an upgrade; commit 6d2c692 fixed that path.

After this plan, three more things work that do not today. First, when a session's worker and its harness files are lost and the user resumes it, Mjolnir restores the newest verified backup of the conversation the user was actually in, even if they had run `/clear` since the row was last written, instead of failing with "missing native history". It still refuses to restore a backup that is older than the conversation on record. Second, Move picks the right conversation to carry over or discard. Third, the session wiki, the resume and import candidate lists, and the API show the conversation the worker is actually running.

To see it: in an isolated instance, start a session, run `/clear`, let a backup publish, kill the worker and delete its harness profile directory, then run `mj resume`. Today this ends in a missing-history error; afterwards the session resumes in the post-clear conversation (its transcript continues after the clear).

## Progress

- [x] (2026-12-05 17:00Z) Diagnosis, first fix (6d2c692) pushed as 67f82f06d; reader audit and reconnaissance complete.
- [ ] Milestone 1: identity revision side table, triggers, explicit bumps at new-worker handoffs, compatibility test.
- [ ] Milestone 2: capture records the revision in force at admission; race test with `live_sync_build_before_publish`.
- [ ] Milestone 3: repair accepts a current-revision mirror's identity and carries it through staging and launch; repair tests and end-to-end scenario.
- [ ] Milestone 4: one accessor for the current conversation; Move, session wiki, candidate lists and API move onto it.
- [ ] Milestone 5: rename the record field so live code cannot mistake the row for the current conversation.

## Surprises & Discoveries

- Observation: the generic session save rewrites `native_session_id` on every save, even when unchanged.
  Evidence: `mj-store/src/database/state_io.rs:752-771,802-810` is an `INSERT ... ON CONFLICT(session_id) DO UPDATE` that assigns `native_session_id = excluded.native_session_id`. A trigger on that column must therefore compare old and new values, or it would fire on every metadata save.
- Observation: no runtime code writes `sessions` with `INSERT OR REPLACE`, which would delete and reinsert the row and reset row-local data. Only historical import and migration SQL inserts sessions.
- Observation: mirror publication and in-place worker replacement are excluded by different mechanisms (a project-memory sync guard versus a worker lifecycle permit), so neither the SQLite write order nor the mirror generation number tells whether a backup was captured before or after a worker handoff. Evidence: `mj-session-runtime/src/session_manager/live_sync_run.rs:180-234` picks the generation before asking the worker for a cut, and `:319-375` publishes later; `mj-controller/src/controller/worker_restart.rs:469-477` adopts under a different owner.

## Decision Log

- Decision: while a worker exists, its relay journal owns the native session ID; the row holds the identity as of the last lifecycle handoff and is never a live copy.
  Rationale: the worker changes conversations without the daemon (clear, unused-thread replacement) and must keep working while no daemon is attached. A live copy in the row would need a durable fence against late snapshots and would break readers that use the row as a lifecycle change detector (`mj-store/src/recovery_gate.rs:18`, Move fingerprint and queue replay at `mj-controller/src/controller/move_session.rs:1747,5259`, startup delivery at `mj-daemon/src/daemon/state.rs:634`): a plain `/clear` would make queued work look superseded.
  Date/Author: 2026-12-05, parent session of #1767 (operator approved landing 6d2c692 first and planning the rest).
- Decision: order backups against handoffs with a durable per-session "identity revision" kept in a side table maintained by SQLite triggers, not a new column on `sessions`.
  Rationale: older daemon builds do not know the new data. A trigger fires on their writes too, so a change of the row's ID by any daemon version advances the revision; that keeps the migration compatible. The repository already uses this pattern for `session_incarnations` (`mj-store/src/database/schema.rs:1660-1671`). A side table also keeps the generic upsert's column list untouched.
  Date/Author: 2026-12-05, parent.
- Decision: the revision advances on (a) any change of the row's ID, by trigger, and (b) every handoff that starts a new worker or journal with the same ID, by explicit store call. It does not advance on worker reconnects, checkpoint finishes that write an unchanged ID, or generic saves.
  Rationale: what repair must detect is "a different worker or journal may have produced newer history since this backup was admitted". Reconnects do not start a new worker; bumping on them would invalidate every backup at each daemon restart and bring back the refusal this plan removes.
  Date/Author: 2026-12-05, parent.
- Decision: classify the migration as compatible. Older daemons ignore the side table; the triggers advance it whenever they change the row's ID. The known residual gap: an older daemon that starts a new worker with the same ID does not bump the revision. That matters only if, while running an older daemon against the upgraded store, a worker loses its journal, falls back to the row's older ID and produces new history, and then a later repair under a new daemon restores a backup captured before that. This is recorded rather than closed, because closing it would require raising the compatibility floor.
  Date/Author: 2026-12-05, parent.
- Decision: repair reads the revision from the mirror manifest and the store; the archive manifest format does not change.
  Rationale: the decision is made in `recover_missing_parent_data`, which has the selected mirror generation and its manifest. Legacy archives keep the conservative equality check.
  Date/Author: 2026-12-05, parent.

## Outcomes & Retrospective

Nothing yet beyond the first fix.

## Context and Orientation

Terms used in this plan:

The daemon (`mj daemon-run`, crates `mj-daemon` over `mj-controller`) is Mjolnir's control plane. It owns the SQLite store (crate `mj-store`, schema in `mj-store/src/database/schema.rs`) and lifecycle operations such as restart, suspend, resume and Move. A worker (crate `mj-worker`, Cargo package `brokk-mj-worker-runtime`) runs one session's harness and keeps a durable relay journal in `relay.db` under the worker root. The relay journal records harness events, including `SessionOpened` and `ContextCleared`, which carry the native session ID. `select_resume_session` in `mj-worker/src/worker_runtime/unix/dispatch.rs:2559-2574` picks which conversation to resume: the journal's ID if it has one, otherwise the `native_session_id` from the worker's launch configuration (`launch.json`, which the daemon fills from the row).

The daemon's view of a live worker is the relay projection: `snapshot.operational.native_session_id` on a `ManagedSessionSnapshot`, reachable through `ManagedSessionConnection::operational()` and `snapshot()` (`mj-session-runtime/src/session_manager/standalone.rs:1025-1041`) and published by the session actor through `ManagedSessionView` (`mj-session-runtime/src/session_manager/actor.rs:831-875`).

A mirror is a continuously refreshed backup of a session: the worker takes a consistent cut, the daemon materializes it, and `database::publish_generation` records it in `session_mirrors` with a generation number and the serialized mirror manifest (`mj_checkpoint::mirror::Manifest`, `mj-checkpoint/src/mirror.rs:10-33`). The cut includes `native_use_evidence` (type `NativeSessionUseEvidence`, `mj-core/src/relay/snapshot.rs:2095-2103`), the native ID the worker held at the cut. Since 6d2c692, archives synthesized from a mirror take their `native_session_id` from that evidence (`mj-controller/src/controller/checkpoint/mirror_source.rs:143-155,288-300`), falling back to the row only for workers too old to record evidence.

Repair is `recover_missing_parent_data` in `mj-controller/src/controller/resume/repair.rs`. It runs when a session's worker is dead and its harness files are missing. It selects the newest verified restore source (`select_restore_source`), builds an archive from it (`:1195-1200`), and today refuses with a persisted missing-history error if the row's ID differs from the archive's (`:1204-1215`). That check exists to stop a restore from silently reverting to an older conversation. Example: a backup captured with conversation A, then a clear to B, then a restart that writes the row as B, then the worker dies before the next backup; restoring the A backup would silently lose B. But since a clear does not write the row, the same check also refuses the good case: the backup holds B, the row still says A, and B is newer. Nothing durable says which of the two is newer; this plan adds that.

Writers of the row (all specific-column `UPDATE`s except the generic save): `mj-store/src/database/sessions.rs:1210-1218` (resumed publication), `:1375` (sets NULL on disconnect), `:2650-2652` (`adopt_native_session_id`), `:2703-2709` (worker-connected publication, `coalesce`), `:2880-2882` (checkpoint save), `mj-store/src/database/events.rs:337-339` (checkpoint finish), `mj-store/src/database/session_create.rs:281-282` (create retry sets NULL), `mj-controller/src/controller/worker_restart.rs:93-102` (unpark writes the destination ID), and the generic save in `state_io.rs:752-810`.

## Plan of Work

Milestone 1 adds the identity revision. Add a compatible migration at the next schema revision (see `mj-store/src/database.rs:34-43` for `SCHEMA_VERSION`, and the pattern in `schema.rs`: an `if version < N` block, run in the migration transaction, with a comment classifying it as compatible and giving the reason). It creates `session_native_identity_revisions(session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE, revision INTEGER NOT NULL) STRICT`, backfills one row with revision 0 for every existing session (the sessions table is small; this is not one of the large blob tables), and adds two triggers. `AFTER INSERT ON sessions` inserts revision 0 for the new session (use `INSERT OR IGNORE` so replays are harmless). `AFTER UPDATE OF native_session_id ON sessions WHEN OLD.native_session_id IS NOT NEW.native_session_id` increments that session's revision. `IS NOT` is SQLite's null-safe inequality, so setting NULL or changing the value both count, and the generic save's unchanged rewrite does not. Do not raise the compatibility floor.

In `mj-store`, add `pub fn native_identity_revision(session_id: &str) -> Result<u64>` and `pub fn advance_native_identity_revision(tx, session_id: &str)`; the second is called inside the same transaction as the explicit same-ID new-worker handoffs. Those handoffs are `adopt_native_session_id` (in-place restart and its startup recovery), resumed publication (`sessions.rs:1210-1218`), unpark (`worker_restart.rs:93-102`) and the repair restore added in milestone 3. If the handoff also changes the value, the trigger already bumped it; to keep "one handoff, one bump", these call sites bump only when the old and new IDs are equal. The simplest form is one store helper, `record_native_handoff(tx, session_id, id: Option<&str>)`, that performs the `UPDATE` and bumps only when the value is unchanged, so the call sites cannot get this wrong. Reconnect publication (`:2703-2709`), checkpoint save and finish, and the generic save never call it.

Milestone 2 makes a backup record the revision it was admitted under. In `mj-session-runtime/src/session_manager/live_sync_run.rs`, the blocking store call at `:180-184` that loads the published generation also reads `native_identity_revision` in the same read transaction. Add a store function that returns both, so the two values come from one snapshot. Thread the value through the build into a new field on `mj_checkpoint::mirror::Manifest`: `#[serde(default)] pub native_identity_revision: Option<u64>`, documented as "the session's identity revision when this capture was admitted, before the worker's cut; None for legacy manifests". It is serialized into `manifest.json` at `:338-347` and published as part of `manifest_json`. Do not sample the revision at publication time: a capture admitted before a handoff and published after it must carry the older revision.

Milestone 3 changes repair. In `recover_missing_parent_data`, when the source is `RestoreSource::Mirror(generation)`, read the mirror manifest's `native_identity_revision` and the evidence ID (`selection.mirror_fields...native_use_evidence`). Then read the store's current revision. If the manifest has a revision equal to the current one and the evidence names an ID, that ID is the chosen identity even when it differs from the row: no new worker or journal has started since the capture was admitted, so the backup reflects the newest history any worker produced. Otherwise (a legacy archive, a legacy manifest, no evidence, or a stale revision) keep today's rule: the row's ID must equal the archive's, or repair refuses with the existing message. Carry the chosen ID through recovery. The restore seeds a fresh journal, so the worker falls back to the launch configuration's ID. The launch configuration built at `:1055-1073` and the staging at `:1342-1354` must therefore use the chosen ID, and the row must be written to the chosen ID through `record_native_handoff` before the worker launches, replacing the `is_none()`-only adoption at `:1378-1386`. That way a retry after a crash sees a consistent row. Preserve the existing behavior when the archive has no native payload, and when a journal survived.

Milestone 4 adds one accessor for the current conversation, for readers that need the conversation the user is in rather than a change detector. In `mj-daemon`, add `fn current_native_session_id(&self, session_id: &str) -> Option<String>`. It returns the relay projection's ID when the session actor has a connected worker, and the row otherwise. Use it in `mj-daemon/src/daemon/views.rs:404-417` (import and resume candidate dedup) and in the daemon's session API projection that `mj-tui/src/resume.rs:805-816` consumes. The session wiki (`mj-sessionwiki/src/sessionwiki/top_level.rs:58-89`) gets the same value through whatever daemon state it is built from. If it only has records, pass the accessor's values in rather than giving it a second lookup. Move does not use the accessor: it holds the lifecycle permit and takes a final barrier, so `move_session.rs:4106-4114` (native prior for cross-harness handoff) and `:4206-4213` (the parked Move's discard identity) use the barrier's `native_use_evidence` ID, falling back to the row only for legacy workers, the same rule as `mirror_source.rs`. Leave the change-detector readers listed in the Decision Log on the row.

Milestone 5 renames `SessionRecord.native_session_id` (`mj-core`) to `handoff_native_session_id` with `#[serde(rename = "native_session_id")]`, so stored JSON and wire formats do not change. Fix every use. Each remaining direct reader is then visibly reading the handoff identity; review that list once more against milestone 4. The SQL column keeps its name, as AGENTS.md requires for stored schema names.

## Concrete Steps

Work from the repository root on the current branch (`master`); do not create branches. Build and test with the dev profile. Run every `cargo test` outside the restricted sandbox. Check that each filtered run executes at least one test, because Cargo reports success when a filter matches nothing.

    cargo test -p brokk-mj-store native_identity_revision
    cargo test -p brokk-mj-session-runtime live_sync
    cargo test -p brokk-mj-controller recover_missing_parent
    cargo clippy -p brokk-mj-store -p brokk-mj-session-runtime -p brokk-mj-controller -p brokk-mj-daemon --all-targets -- -D warnings
    cargo fmt --all --check

The end-to-end scenarios live in `tests/e2e/live_checkpoint_restore.py`. Run them against a built CLI and a musl worker in a named isolated instance, never the default instance, the same way the `originless-clear-restart` scenario runs (see its invocation near the `--scenario` choices). Stop the instance daemon afterwards and verify its PID exited.

## Validation and Acceptance

Milestone 1 is accepted when a store test proves compatibility. Extend `compatible_migration_preserves_new_data_through_existing_session_writes` in `mj-store/src/database/tests.rs:260-332`, or add a sibling next to it. Migrate a store, then perform writes exactly as an older daemon would: the generic upsert without any knowledge of the side table, a specific-column `UPDATE` changing the ID, one setting NULL, and one rewriting the same ID. Assert that the revision advanced exactly on the value changes, that it did not move on the unchanged rewrite, and that inserting a session creates its revision row. This fails before the migration exists and passes after.

Milestone 2 is accepted by an ordering test that uses the existing pause hook `live_sync_build_before_publish` (`live_sync_run.rs:349`). Admit a capture while the row is A at revision r, pause it after the build, perform a same-ID new-worker handoff through `record_native_handoff` (revision becomes r+1), then let it publish. The published manifest must say r. Repair must then refuse to let that backup override the row. The test must also reopen the store (simulating a daemon restart) before running repair, so the decision rests only on durable data.

Milestone 3 is accepted by two repair tests extending `mirror_restore_native_repair_resynthesizes_after_failure` (`mj-controller/src/controller/resume/repair.rs:496-570`). In the first, the row is A, the mirror's evidence is B and its revision is current: repair restores, the launch configuration and row both name B, and the restored worker opens B. In the second, the revision is stale: repair refuses with the existing missing-history message and keeps every file. It is also accepted by a new end-to-end scenario, `clear-then-repair`, in `tests/e2e/live_checkpoint_restore.py`: start a session, `/clear` (send it through the asynchronous prompt API, because `mj prompt /clear` hangs; see #1768), complete one turn in the new conversation, wait for a published mirror, stop the worker and delete its harness profile directory, run `mj resume`, and assert that the session runs and the worker's reported native ID is the post-clear one. Before this change the scenario fails with "missing native history".

Milestone 4 is accepted when, in the isolated instance after a `/clear`, the session API and the resume candidate list report the post-clear ID while the worker runs, and a Move of that session carries over the post-clear conversation. Extend the existing Move tests in `mj-controller` that cover the native prior, rather than adding a new family.

Milestone 5 is a rename: `cargo check` on the affected crates and the suites above stay green, and stored-JSON golden or fixture tests show no format change.

## Idempotence and Recovery

The migration uses `CREATE TABLE IF NOT EXISTS`, `CREATE TRIGGER IF NOT EXISTS` and `INSERT OR IGNORE`, and runs inside the migration transaction, so a failed attempt rolls back and a retry is safe. Never edit an already-applied migration; a later correction gets a new revision. Test only against isolated `MJ_CONFIG_DIR`/`MJ_DATA_DIR` or a named `--instance`. Repair changes are guarded by the existing liveness probe (`repair.rs`: the worker must be proved dead before recovery), so a retry after a failed repair repeats the same decision from durable data.

## Artifacts and Notes

The #1767 incident log line that motivated this work:

    WARN mj_daemon::worker_upgrade: background worker upgrade failed session_id=30d8cd04… error=replacement worker opened native session ca7f742c-…, expected 60c3c22e-…

The reader audit that classifies every reader of the row is in the #1767 issue comment "Fix status and remaining work".

## Interfaces and Dependencies

In `mj-store` (database module next to the other session writers):

    pub fn native_identity_revision(session_id: &str) -> Result<u64>;
    pub fn load_published_generation_with_identity_revision(session_id: &str)
        -> Result<(Option<PublishedGeneration>, u64)>;   // one read transaction
    pub(crate) fn record_native_handoff(tx: &Transaction, session_id: &str, id: Option<&str>) -> Result<()>;
        // UPDATE sessions SET native_session_id = ?; bump the revision only if the value is unchanged
        // (the trigger bumps changed values)

In `mj-checkpoint/src/mirror.rs`, `Manifest` gains:

    #[serde(default)]
    pub native_identity_revision: Option<u64>,

In `mj-daemon`:

    fn current_native_session_id(&self, session_id: &str) -> Option<String>;
        // relay projection when a worker is connected, otherwise the row

No new crates or dependencies.
