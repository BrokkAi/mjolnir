# Reconcile only the sub-agents whose stored state changed since they were last checked

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md` (repository root), and must be maintained in accordance with it.


## Purpose / Big Picture

A Mjolnir session can start sub-agents ("children"). When a child finishes a turn, or a message to it fails, the daemon must tell the parent once, by writing a report into the parent's durable mailbox. The code that works out what the parent has not been told yet is called the reconcile (`reconcileChildren` in `go/internal/daemon/server_runtime_api.go`). Today it recomputes everything from scratch for every child of the parent each time it runs, and it runs for every parent with a child that is not cleanly stopped every 5 seconds (the mailbox maintenance sweep), plus on many child events. Parked children (idle children whose worker was shut down to save resources) count, and they accumulate: a live store has about 4,000 of them. A CPU profile of a busy daemon showed this re-reading at about 22% of the daemon's CPU in steady state (16.5% loading each child's mailbox delivery history, 5.6% loading each child's progress snapshot), almost all of it re-deciding "already reported, nothing new" for parked children that cannot have changed.

After this change, the store itself records, for every child, a counter of changes to the stored rows the decision reads, and the last counter value at which a reconcile reached a conclusion that rests only on stored rows. A reconcile examines only the children whose counter moved, plus the few whose decision depends on state held in memory (a running worker, a close in progress, the parent's worker queue). The reports the parent receives are exactly the same. The cost of the sweep falls from "every reportable child every 5 seconds" to "children that changed".

You can see it working through the tests under Validation, which drive real children through finish, park, failed message and close, and check that every report is still delivered once while unchanged parked children are not loaded, and afterwards through the parent agent profiling the installed daemon.


## Progress

- [x] (2026-12-09) Milestone 1: revision 191 adds the `subagent_report_marks` table, its partial index and the triggers; `database_subagent_report_marks.go` holds the SQL and the store functions; compatibility, trigger and relation tests in `database_subagent_report_marks_test.go`.
- [x] (2026-12-09) Milestone 2: `reconcileChildren` selects the children to examine, settles the committed records, examines them with the unchanged decision code, and records checks for conclusions that read no daemon memory.
- [x] (2026-12-09) Milestone 3: the mailbox sweep reconciles parents with a changed child plus parents whose own worker may hold a queue; tests in `server_runtime_api_report_checks_test.go`.
- [ ] Commit and push to origin/master (do not install).


## Surprises & Discoveries

- Observation: the counters cannot live in `subagent_sessions` as first planned. The daemon's committed-state observer (`observedTables` in `go/internal/store/database_committed.go`) installs a temporary trigger on every `subagent_sessions` update that publishes a "relation changed" record. A counter that moves on every projected event of a child would publish a relation change each time.
  Evidence: `observedTables` lists `{"subagent_sessions", "relation", "child_session_id"}` and its `UPDATE` trigger has no column filter. The counters are in a table of their own, `subagent_report_marks`, which the observer does not watch.

- Observation: the decision reads inputs that live in daemon memory or change with time, beyond the plan's list. The final list of inputs that make a conclusion unrecordable, each found by reading `notificationChildren`, `childSnapshots`, `resolveChildStates`, `childState`, `core.ReportStateOf` and `reconcileChildren`: (1) a live worker: the record may be running (`recordMayBeRunning`), which brings the session handle, the worker's liveness, `operational.RecordedHandbacks`, `LocallyReportedFinishes` and `childHandbackPending`; (2) a close in progress (`CloseIsRequested`) or a park in progress (`ChildLife` parking or closing); (3) an open or unknown review (`ChildReview(...).holds()`); (4) an orchestrator with active sub-agents (`orchestratorActiveChildren` reads other sessions' rows); (5) the daemon's record of rejected logins, and the login on disk, read when a failed turn has a credential cause or a failed wake carries authentication evidence (`childState`); (6) time: a report still owed (`core.ReportStatePending` or `ReportStateHeld`) depends on the reminder grace period and the give-up deadline; (7) a child with no in-memory record; (8) a child this reconcile just wrote a report or a failure notice for. The plan's list had (1) to (4) and the parent's queue.
  The parent's worker queue is handled the other way round: every child it names (a waiting message or the outcome of one) is examined on every reconcile, and the sweep reconciles every parent whose own record may have a worker. Conclusions that read the queue can then be recorded, because a later queue entry brings the child back.
  Not memory-dependent, so recorded: the profile-health text of a provider fault (`describeChildProfileFailure`) changes only the report's wording, not the verdict or the finish identity.

- Observation: the in-memory committed snapshot can lag the store. The writer commits a job and then publishes it (`databaseWriterRun`), so a reader can see the new counter before `SessionRecord` shows the new record. Reading the counter and then the record could record a check over a record from before the write.
  Evidence: `databaseWriterRun` in `go/internal/store/database_writer.go` calls `operation` and `finishOperation`, then `SendReplace`, and `owner()` in `daemon_owner.go` only borrows what was last published. `store.SettleCommittedPublication` queues an empty job behind the committed one; the writer runs jobs one at a time, so the publication is done when it returns.

- Observation: `materialized_transcript_items` needs no trigger. Every writer of it (`upsertTranscriptItem` from a projection page's `Flush` and from the full replacement) also updates the child's `materialized_sessions` row in the same transaction, which has one.

- Observation: trigger write cost, measured with a throwaway test (50,000 single-row `UPDATE materialized_sessions` statements in one transaction, best of five, in-process `modernc.org/sqlite`): 83.8 microseconds with the triggers against 49.3 without for a child's row, and 77.0 against 47.5 for a session that is nobody's child. A projection page runs up to a handful of such statements and then commits (milliseconds), so the added cost is about 30 microseconds per statement, mostly the trigger program, not the counter update.

- Observation: on the live store 44 parked children whose suspension or move failed stayed unchecked. Cause: `childState` marked every failed wake (a parked session with `last_error`) as reading daemon memory, but only the branch with authentication evidence reads the rejected-login record and the login on disk. Any other failed wake is a plain failure decided from the stored error alone. The rule is narrowed to the authentication branch; `TestReportReconcileRecordsAParkedChildWhoseSuspensionFailed` covers the case.

- Observation: the planner does not pick the partial index for the all-parents query on a store without statistics, so `UncheckedSubagentReportParents` names the index (`INDEXED BY`).


## Decision Log

- Decision: keep the existing decision code (`reconcileChildren` and the functions it calls) and change only which children it is given, instead of moving the finish decision into the store writer.
  Rationale: the decision uses Go logic over several sources (`subagentStatus`, report selection, review holds, hand-back pending, worker receipts). Moving it into the writer would be a large rewrite with a high risk of changing which reports are sent. Selecting children by a store-maintained change counter gives the same results for every child that is examined, and skips only children whose inputs provably did not change since a conclusion that did not depend on memory.
  Date/Author: 2026-12-10, parent agent.

- Decision: the change counter is maintained by SQLite triggers, not by Go code at each write site.
  Rationale: many writers touch the rows the decision reads (projection updates, session record updates, the mailbox outbox and delivery state, the sub-agent relation). A trigger makes "every such write moves the counter" hold for all of them, including writers added later and older daemon builds, in the same transaction as the write. The store already uses triggers this way (for example `mailbox_outbox_live_target` and the native-conversation log trigger in `go/internal/store/database_schema.go`).
  Date/Author: 2026-12-10, parent agent.

- Decision: a reconcile records a check only when its conclusion for that child rests on stored rows alone; a child with a live session handle, a close in progress, a review hold, an active orchestrator wait, or an entry in the parent's worker queue is examined on every reconcile, as today.
  Rationale: those inputs live in daemon memory and can change without any store write, so a stored counter cannot see them. They concern children that are currently active, which are few.
  Date/Author: 2026-12-10, parent agent.


- Decision: the counters are a table of their own, `subagent_report_marks(child_session_id, input_seq, checked_seq)`, with a row per child created by a trigger on `subagent_sessions` insert and backfilled by the migration, instead of two columns of `subagent_sessions`.
  Rationale: see Surprises & Discoveries: the committed-state observer would publish every counter move as a relation change. A foreign key with `ON DELETE CASCADE` removes a child's row with the child.
  Date/Author: 2026-12-09, implementing agent.

- Decision: no trigger on `materialized_transcript_items`, and triggers on `startup_steps`, `materialized_queued_prompts` and `session_turn_usage` besides the plan's list.
  Rationale: transcript writes always accompany a `materialized_sessions` write (see Surprises & Discoveries), so a trigger there would only add cost per streamed item. `startup_steps` feeds the committed start status that `subagentStatus` reads, `materialized_queued_prompts` feeds the delivery status (queued roots), and `session_turn_usage` holds the turns `projectedTurns` reads.
  Date/Author: 2026-12-09, implementing agent.

- Decision: order the in-memory records after the counter read with a writer barrier, `store.SettleCommittedPublication`, called once per reconcile that has children to examine.
  Rationale: the owner refresh only borrows the last publication; it cannot wait for a commit it has not seen. The barrier is an empty write job queued behind whatever committed before the counter read. The decision code keeps reading records through `a.exports.SessionRecord` unchanged.
  Date/Author: 2026-12-09, implementing agent.

- Decision: a check is recorded in its own write after the reconcile's outbox writes, not in the same transaction.
  Rationale: the reconcile's own write of `reported_finish` moves the child's counter, so a same-transaction compare would fail for exactly the children it reported. Those children are examined once more and then recorded, as the plan says. Children that wrote nothing are unaffected.
  Date/Author: 2026-12-09, implementing agent.

- Decision: the sweep reconciles parents with a changed child (one indexed query) and parents in `reportParents` whose own record may be running, not parents of memory-dependent children.
  Rationale: a child whose conclusion is not recorded keeps its counters unequal, so it is already in the changed set. Only the parent's worker queue changes without any store write, and only a parent with a worker has one.
  Date/Author: 2026-12-09, implementing agent.

## Outcomes & Retrospective

Milestones 1 to 3 are implemented. A sweep over a store whose children are all checked loads no child: it runs one indexed query and reconciles only the parents that may have a worker. The first sweep after the upgrade examines every child once, as before, and records the ones whose conclusion read no daemon memory.

Checks that the new tests fail when the protected code is reverted, run by hand: removing the triggers fails the store's trigger test and the daemon's missed-report test; recording the child's current counter instead of the one read fails the race test; not marking a close in progress as memory-dependent fails the missed-report test (the held finish is never reported once the close ends).

Remaining: nothing planned. Not done: `golangci-lint` is not installed on this host, so the lint check CI runs on changed lines was not run locally.


## Context and Orientation

The daemon (`mj daemon-run`, code under `go/internal/daemon`) owns one SQLite database, the store (code under `go/internal/store`, schema and migrations in `go/internal/store/database_schema.go`). Parent and child sessions live in the same store. The tables that matter here are: `sessions` (one row per session, including `state`, `last_error`, `close_kind`, `closing_consent`, `review_json`); `subagent_sessions` (one row per child: `child_session_id`, `parent_session_id`, `request_key`, `record_json` which holds the relation including the `reported_finish` marker, and an unused `notification_epoch`); `materialized_sessions` (the daemon's projection of each session's worker events, including `applied_event_ordinal`, `active_turn_json`, `last_turn_outcome_json`); the transcript and turn tables the projection writes (find them from `store.LoadMaterializedSession` and `projectedTurns`); `mailbox_outbox` (messages to a session, keyed by `target_session_id`); and `mailbox_delivery_state` (what became of each message, keyed by `session_id` of the receiving session).

The reconcile is `func (a *ApiBackend) reconcileChildren(ctx, parentID)` in `go/internal/daemon/server_runtime_api.go`. It calls `notificationChildren`, which lists the parent's children, drops cleanly stopped ones (state `stopped` with no error; `core.SessionRecord.IsCleanlyStopped`), loads each remaining child's mailbox delivery history (`subagentInputProgressAmong`, in `go/internal/daemon/server_runtime_api_subagent_input.go`) and progress snapshot (`childSnapshots`), and computes each child's state and finish. `reconcileChildren` then sorts each child into "not news", "not finished", "already reported" or "ready", collects failed messages to the child, and for ready children and new failures writes reports to the parent's outbox and moves `reported_finish` in one transaction. It is called by `reconcileParentReports(ctx, parentID)` and `reconcileChildReport(ctx, parentID, childID, ordinal)` (same file), which are called from child lifecycle events (`daemon_delegation.go`, `daemon_create.go`, `daemon_subagent_park.go`) and from the mailbox maintenance sweep in `go/internal/daemon/daemon_mailbox_delivery.go` (`reconcileDurableState`, run every `workerSweep` = 5 seconds), which loops over `state.subagentReportParentIDs()`, the in-memory index of parents with a child that is not cleanly stopped (`reportParent` in `go/internal/daemon/daemon_record_index.go`).

Inputs to the decision that live only in daemon memory, found by reading the code: `a.exports.CloseIsRequested(id)` (a close in progress, `daemon_close.go`); `a.exports.ChildReview(ctx, id).holds()` (review host); `a.childHandbackPending` (reads the child's live session view); `orchestratorActiveChildren` for orchestrator children; the parent's worker queue snapshot (`subagentQueueSnapshot`, which gives `inputProgress.QueueKnown`, pending messages and failures recorded in the parent's queue); the worker's locally reported finishes (`operational.LocallyReportedFinishes` from the child's session handle); and the in-memory committed snapshot of session records (`a.exports.SessionRecord`). Verify this list as the first step of Milestone 2 by reading every input of `notificationChildren` and `reconcileChildren`, and record the final list in Surprises & Discoveries.

The repository's migration rules are in `AGENTS.md` under Testing Guidelines and in `.agents/docs/schema-migrations.md`: every change gets a new revision; classify it as compatible or breaking with a reason beside it; keep startup migrations O(1) on large tables; never rewrite an applied migration. Read both before writing the migration.


## Plan of Work

Milestone 1 adds the schema (as built, the two counters are in a table of their own, `subagent_report_marks`, not in `subagent_sessions`; see the Decision Log). In `go/internal/store/database_schema.go`, add a new revision that adds two columns to `subagent_sessions`: `report_input_seq INTEGER NOT NULL DEFAULT 1` (moves on every write to a row the decision reads for this child) and `report_checked_seq INTEGER NOT NULL DEFAULT 0` (the `report_input_seq` value at which a reconcile last reached a conclusion that rests on stored rows alone). The defaults make every existing child "changed" after the upgrade, so the first sweep examines every child once, exactly as today, and is cheap afterwards. `subagent_sessions` has one row per child (tens of thousands at most), so the additive `ALTER TABLE` is O(1) DDL and needs no backfill. Add a partial index on `subagent_sessions(parent_session_id)` with `WHERE report_input_seq <> report_checked_seq`, so "which parents and children need a look" is an index scan over changed rows only. Add `AFTER INSERT`, `AFTER UPDATE` and `AFTER DELETE` triggers (as applicable) that run `UPDATE subagent_sessions SET report_input_seq = report_input_seq + 1 WHERE child_session_id = <the affected session>` on: `materialized_sessions` (keyed by `session_id`); every other projection table the decision reads for the child (turn outcomes, the transcript rows used for answer spans; find them by following `childSnapshots` and `LoadChildAnswerMessages` into the store); `sessions` (keyed by `session_id`); `mailbox_outbox` (keyed by `target_session_id`; on update also the old target); `mailbox_delivery_state` (keyed by `session_id`); and `subagent_sessions` itself on `UPDATE OF record_json, parent_session_id` (an `UPDATE OF` trigger that writes a different column does not fire itself again). Classify the migration as compatible, with the reason: older daemons do not read the new columns, their writes fire the same triggers so the counter stays correct whichever build writes, and the triggers only touch the new columns. Check the write cost: `materialized_sessions` is updated on every applied worker event, so its trigger adds one indexed `UPDATE` by primary key per event for sessions that are children, and none for others (the `WHERE` finds no row). Note the measurement in Surprises & Discoveries.

Milestone 2 changes the reconcile. Give `notificationChildren` an explicit set of children to examine, and make `reconcileChildren` decide only those. The set is: children whose `report_input_seq <> report_checked_seq`; children with a live session handle (a running worker); children named in the parent's worker queue snapshot (pending or failed entries); children with a close in progress, a review hold or an active orchestrator wait; and, for `reconcileChildReport`, the child asked about. Children outside the set keep their last conclusion: the reconcile writes nothing for them and reports them as "already reported or not news" to callers that ask about a specific child only when that child is in the set (so `reconcileChildReport` always examines its child).

To record a check without a race, read each examined child's `report_input_seq` before reading any of its inputs, and read the durable inputs from the store (or from a committed snapshot that is at least as new as that read; the in-memory committed snapshot can lag the store, so if you use it, refresh it after reading the counters, through the owner refresh in `daemon_owner.go`, and say how you established the ordering in the Decision Log). At the end of the reconcile, for each examined child whose conclusion rested on stored rows alone (no live handle, no close in progress, no review hold, no orchestrator wait, not named in the parent's queue, and the parent's queue was known), set `report_checked_seq` to the value read at the start, with `UPDATE subagent_sessions SET report_checked_seq = ?observed WHERE child_session_id = ? AND report_input_seq = ?observed`, in the same transaction as the reconcile's outbox writes when there are any. If any input changed after the read, the counter has moved, the `UPDATE` matches nothing, and the child is examined again next time. The reconcile's own write of `reported_finish` moves the counter through the trigger, so a child that was just reported is examined once more on the next sweep and then recorded; that is expected and cheap.

Milestone 3 changes the callers. In `go/internal/daemon/daemon_mailbox_delivery.go`, the sweep's parent list becomes: parents with a changed child (from the partial index, one query) plus parents of children in the memory-dependent set (from the daemon's live sessions). Drop the use of `subagentReportParentIDs` for the sweep if nothing else needs it (search for other uses before removing the in-memory `reportParents` index). Event-triggered reconciles keep calling `reconcileParentReports`, which now examines only the selected children. `list_agents` (`executeListAgents`) is unchanged: it still lists every child.


## Concrete Steps

Work from `/home/jonathan/Projects/mjolnir`. Use `go/scripts/go-dev` (package paths relative to `go/`). Run tests outside any sandbox. Do not run whole-module or race-detector suites locally.

    cd go
    scripts/go-dev build ./...
    scripts/go-dev test ./internal/store -run 'Migration|Schema|Subagent|Report' -count=1 -v
    scripts/go-dev test ./internal/daemon -run 'Reconcile|Notification|Report|Park|Mailbox|SubagentInput|FailedDeliver' -count=1 -v
    scripts/go-dev vet ./internal/store ./internal/daemon
    GOOS=darwin go vet ./internal/store ./internal/daemon
    GOOS=windows go vet ./internal/store ./internal/daemon
    gofmt -l internal/store internal/daemon

Check each `-run` filter ran tests (`[no tests to run]` still prints `ok`). Never point anything at the default instance or `~/.local/share/mjolnir`; tests use their own `MJ_DATA_DIR`.


## Validation and Acceptance

Add only the test kinds `AGENTS.md` allows ("Which tests to add"); these are integration (schema against data access and older revisions) and tricky-condition tests (staleness, races, migration compatibility), next to the code, using the existing daemon test harness for sub-agents (find it from the existing tests of `reconcileChildren` and `notificationChildren`, for example `server_runtime_api_login_report_test.go`).

First, a migration test: apply the new revision to a store at the previous revision that holds children in several states, and check that every existing child is selected once, that the triggers move the counter on a write to each covered table, and that a write through the previous revision's code (the repository's existing pattern for older-writer compatibility tests in `go/internal/store`) also moves it.

Second, a missed-report test: with a parent and several parked children all already reported and recorded as checked, (a) finish a turn in one child through the normal projection path, (b) fail a message to another through the outbox, (c) request a close of a third; after one sweep the parent must hold exactly the reports and failure notices it holds today for those events, and the other parked children must not have been loaded (assert through a counter or hook on the per-child load that the test can read). The test must fail if a trigger is removed.

Third, a race test for recording: change a child's stored input after the reconcile has read the child's counter and before it records the check (use the hook the test harness provides for interleaving, or add a narrow test hook), and assert the child is examined again and its report is delivered.

Acceptance: the commands under Concrete Steps succeed, the new tests pass, and each fails when the code it protects is reverted (check once by hand; note it in Outcomes).


## Idempotence and Recovery

The migration is additive and runs once per store revision. If it fails, the transaction rolls back and the daemon reports the error at startup; fix and rerun in an isolated `MJ_DATA_DIR`. Never test the migration against the live store; copy only the needed tables plus `schema_migrations` and `user_version` into a temporary directory if you need realistic data, as `AGENTS.md` describes.


## Artifacts and Notes

Profile of the installed daemon before this plan (15-second `perf` sample, share of all daemon CPU, about 4.3 cores in use): `ProjectedMailboxDeliveries` 16.5%, `childSnapshots` 5.6%, both under the reconcile. Live store shape: 3,968 parked and 5,094 stopped child sessions; largest parents hold 901, 305, 302, 268 and 257 children.


## Interfaces and Dependencies

No new libraries. At the end, the table `subagent_report_marks` (one row per child: `input_seq`, `checked_seq`) has its partial index and its triggers (revision 191, `go/internal/store/database_subagent_report_marks.go`); `notificationChildren` takes the children to examine; `store.ReadSubagentReportMarks` returns a parent's changed children and any named ones with their `input_seq`; `store.UncheckedSubagentReportParents` lists the parents with a changed child; `store.RecordSubagentReportChecks` records checks with the compare described above; and `store.SettleCommittedPublication` orders the in-memory records after a counter read.

Follow `AGENTS.md`: gofmt, sum-type switches exhaustive, no new packages, report errors, commit only files you changed (never `git add -A`), commit directly to `master` and push to `origin/master`; on rejection `git fetch` and `git merge origin/master`, then push. Do not run `scripts/install.sh`.

Revision note (2026-12-09, implementing agent): Milestones 1 to 3 implemented. The counters moved to their own table (`subagent_report_marks`) because the committed-state observer publishes every `subagent_sessions` update as a relation change; the list of memory-dependent inputs grew (time, rejected logins, orchestrators, no in-memory record); a writer barrier orders the in-memory records after the counter read. The Decision Log and Surprises & Discoveries give the reasons.
