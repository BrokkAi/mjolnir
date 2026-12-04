# Durable lifecycle failure notices

This plan makes a failed session action leave a durable notice in the
conversation even when the worker is stopped or replaced before the notice is
submitted.

## Purpose

When `mj restart`, `mj suspend`, `mj resume`, `mj move`, or a phone action
fails, the daemon publishes the failure result and then submits a
`RecordNotice` command to the session's worker so the failure appears in the
conversation. The submission is deliberately after publication: submitting
before it can queue behind a connection lease whose release depends on the
result waiter, which hung CI. The ordering leaves a race. An immediate retry,
or a following Restart/Suspend/Move, can stop or replace the worker before the
relay accepts the command. The notice then exists only in the daemon log and
the session's `last_error`, not in the conversation the user is reading.

After this change, a user who sees a failed action and immediately retries it
still finds the failure notice in the conversation. The notice may arrive
after the retry has started, or after the next worker starts, but it is not
lost when the worker that saw the failure is gone.

## Current state and constraints

The failure path is in `mj-daemon/src/daemon/lifecycle.rs` around the
`failure_notice` computation and its `session_manager.session(...).submit(...)`
call after `result_tx.send_replace`. A second copy of the same pattern records
failed phone actions in `mj-daemon/src/server_runtime/run.rs` after
`done.send`.

The worker relay already makes command retries idempotent. `submit_command`
returns the recorded `Accepted` response when the same command ID is submitted
again (`mj-worker/src/relay/commands.rs`, the `handled_commands.get(command_id)`
branch). `RecordNotice` is a relay-local command, so a retry with the same
command ID records the notice once and cannot change its meaning.

The daemon owns the SQLite store. Adding a table is a compatible migration when
the table is additive, references `sessions(session_id)` with
`ON DELETE CASCADE`, and older builds can ignore it. The compatibility floor
stays 173; the schema revision moves from 174 to 175.

The result must stay independent of relay acknowledgement. Persisting the
notice is a short local SQLite write before publication. Relay submission
remains after publication and runs in a spawned task, so a slow or unavailable
worker never delays the lifecycle result or the next admission.

## Design

A new table stores one row per undelivered notice:

    CREATE TABLE IF NOT EXISTS session_notices (
        command_id TEXT PRIMARY KEY,
        session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
        text TEXT NOT NULL,
        created_at_ms INTEGER NOT NULL
    ) STRICT;

An index on `(session_id, created_at_ms)` serves the per-session delivery query.
The command ID is generated once at insertion and reused for every delivery
attempt, so duplicate submissions are idempotent. The text is the already
public failure sentence; this table never stores raw diagnostics.

The store module `mj-store/src/database/notices.rs` exposes:

    pub struct SessionNotice { pub command_id: String, pub session_id: String, pub text: String }

    enqueue_session_notice(session_id: &str, text: &str) -> Result<SessionNotice>
    load_session_notices(session_id: &str) -> Result<Vec<SessionNotice>>
    load_all_session_notices() -> Result<Vec<SessionNotice>>
    delete_session_notice(command_id: &str) -> Result<()>

The synchronous functions use the same `submit_database_write` path as other
store writes. Deleting a missing row succeeds, because two delivery tasks may
race after an idempotent retry.

The daemon helper `spawn_pending_notice_delivery(state, session_id)` in
`mj-daemon/src/daemon/notices.rs` loads that session's rows, tries each one
through `session_manager.session(session_id).submit(command_id,
RelayCommand::RecordNotice { text })`, deletes rows the relay accepts, and
retries the rest with exponential backoff and a bounded attempt count. Missing
or stopped workers make `session()` fail; the task then leaves the rows in the
table. The helper never runs on the result channel, never holds an admission,
and is safe to start several times for the same session because the relay
deduplicates command IDs and row deletion is idempotent.

The lifecycle failure path changes in this order:

1. Compute the public notice text, as today.
2. Persist the notice before `owner.complete_lifecycle` and
   `result_tx.send_replace`. A store error is logged and the path falls back to
   the existing post-publication attempt, so a store failure cannot turn a
   failed action into a stuck one.
3. Publish the result.
4. Spawn `spawn_pending_notice_delivery` for the session. The failure's own
   notice is delivered here when a worker is still attached.

Every completed lifecycle operation, successful or failed, spawns the same
helper for its session after publication. This is what delivers a notice left
by an earlier failure: the next Restart/Resume/Move start creates a worker and
the completion flush records the notice. A Suspend leaves the row for the next
Resume. A Move carries the row with the shared store; the destination daemon's
Move completion or its startup restore delivers it.

At daemon startup, after `restore_startup_deliveries`, the daemon loads all
pending notices and starts the helper for each session. Workers reattach
asynchronously, so the helper's bounded backoff covers that window; a notice
that misses it is delivered by the next lifecycle completion.

The phone-action failure path in `mj-daemon/src/server_runtime/run.rs` uses the
same sequence: persist the notice before `done.send`, then spawn the helper.
Both paths share the store row and delivery helper; there is one owner of
delivery and one idempotent command identity.

## Milestones

Milestone 1, store. Add migration 175, bump `SCHEMA_VERSION` to 175, add
`notices.rs` and its module wiring, and test enqueue/load/delete plus the
`ON DELETE CASCADE` cleanup. Run the full `brokk-mj-store` lib suite because
the schema revision and migration ledger change.

Milestone 2, lifecycle. Add the lifecycle persistence step, the delivery
helper, the per-completion flush, and the startup restore. Add a daemon test
that leaves a notice for a session with no worker, verifies the row survives,
then makes a worker available and verifies the notice is submitted and the row
is deleted. Extend an existing lifecycle failure test if it can control the
worker replacement; otherwise test the helper and the persistence seam
directly.

Milestone 3, phone actions. Move the phone notice persistence ahead of
`done.send` and use the helper after it. Reuse the store and helper tests; add
a focused test only if the phone path has an existing fixture that can fail an
action and inspect the conversation.

Milestone 4, validation. Run the changed crates' tests, `cargo fmt --all
--check`, and clippy with `-D warnings`. Because the schema changed, run the
`brokk-mj-store` lib suite and the daemon lifecycle tests. Push after review.

## Surprises

The first implementation attempt must not reuse the startup-step queue. A
startup step added while a session is already running is not drained until the
daemon restarts, because `restore_startup_deliveries` and the initial create
path are the only places that start that queue. Reusing it would leave the
notice undelivered in the common immediate-retry case.

`WorkerLaunchConfig.initial_commands` is also unsuitable. The worker marks
every initial command as already applied when the snapshot has accepted a
prompt, so an established session's next launch would skip the notice.

## Progress

- [x] Milestone 1: store and migration
- [x] Milestone 2: lifecycle path and delivery helper
- [x] Milestone 3: phone action path
- [x] Milestone 4: validation and push

## Decisions

The delivery helper waits for the session actor instead of relying on a fixed
window: `SessionManagerControl::wait_for_session_ready` returns when an actor
matching the session's desired target registers, so a worker that attaches on
demand after a daemon restart still delivers its pending notice. A session
that is stopped or suspended has no desired actor; the wait then fails and the
row waits for the next Resume/Restart completion to start another round. The
helper keeps a small retry budget for actor churn and submit failures. A
lifecycle failure also starts one round immediately, and every later lifecycle
completion starts another for the same session. No poller is needed, and no
notice is lost when a round ends without a worker because the row remains.

The relay's existing idempotent command handling is the deduplication
mechanism. Two delivery rounds may submit the same command ID concurrently;
both receive `Accepted`, and the second delete affects no rows. This is why the
helper does not need a per-session lock.

The phone-action path uses `spawn_blocking` directly for its store write
instead of the daemon's `blocking` helper because it runs in the server
runtime, outside the daemon module; the write still goes through the single
store writer.

## Surprises

The daemon test needed a child process with `IsolatedTest` and
`install_isolated_test_writer`; `test_runtime_state()` alone reads the default
store. The session also needed the bootstrapped `default` workspace and an
explicit `save_session` before `start_restart_session`, because that entry
point reloads the controller from the store.

The fake remote manager used by the failed-Move test reports a connected
publisher view but not a connected actor view, so delivery waits on actor
registration from `wait_for_session_ready` rather than on
`ManagedSessionView::connected`. The submit itself waits for the relay
connection; a failed submit keeps the row and retries.
