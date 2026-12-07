# Refuse Suspend Atomically While Work Is Active or Untracked Files Changed (#1765)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

Today, calling `mj suspend --session <id>` (or the HTTP `POST /api/v1/sessions/{id}/suspend` endpoint) can stop a session while a background `mj-util` monitor is running, while a turn is starting or running, while prompts or mailbox wakes are queued, or after a short turn edited an untracked file that an earlier preflight approved for discarding. External scripts cannot close these races by polling status before suspending because every read happens outside the suspend operation itself, and even inside the worker a finishing `mj-util` monitor removes itself from its registry before its final completion wake is durably accepted by the relay.

After this change, `mj suspend` (without an explicit `--interrupt` option) refuses synchronously and non-destructively—naming the exact reason and leaving the worker, its monitors, and its processes completely untouched—whenever the session has a live `mj-util` monitor or harness-managed background task, a running or starting turn, queued prompts or undelivered mailbox events (either in the worker relay or in the daemon mailbox outbox), or untracked files that appeared or changed content since the preflight that approved discarding them. Callers that intentionally want to stop running work pass `--interrupt` (`SuspendConsent::interrupt = true`), which authorizes stopping live work while still respecting untracked-file and Git-operation consent separately. A user or automated pipeline can observe this directly by starting a session with a live `mj-util` monitor, running `mj suspend --session <id>`, seeing an immediate precondition refusal naming the active monitor while the monitor continues running to completion, and seeing `mj suspend --session <id> --interrupt` stop and suspend the session cleanly.


## Progress

- [x] (2026-12-05 04:35Z) Completed read-only architectural reconnaissance across `mj-cli`, `mj-client`, `mj-core`, `mj-checkpoint`, `mj-worker`, `mj-session-runtime`, `mj-controller`, and `mj-daemon`.
- [x] (2026-12-05 04:46Z) Authored initial ExecPlan in `.agents/plans/atomic-suspend-refusal.md`.
- [x] (2026-12-05 14:20Z) Milestone 1: Unified `mj-util` monitor lifecycle with `DurableRelay`, fenced pending checkpoint dispatches against late monitor/mailbox admission, and added atomic `ReserveSuspendIdle` relay RPC + protocol 106 capability.
- [x] (2026-12-05 15:40Z) Milestone 2: Added explicit `SuspendConsent::interrupt` / `--interrupt` across CLI, client, server, dashboard, and daemon (gating server `cancel_start` behind `consent.interrupt`), and upgraded untracked and `.mj/keep` `FileIdentity` to streaming BLAKE3 content + mode/symlink-target fingerprints.
- [x] (2026-12-05 15:31Z) Milestone 3: Linearized daemon admission (`startup_prompts` + `mailbox_outbox` pre/post checks, worker `ReserveSuspendIdle` with actionable pre-106 refusal, pre-stop untracked preflight under the held barrier) and carried the continuous barrier lease through normal, without-checkpoint, and borrower suspend paths (with `Closing` / `Recovery` as the post-admission boundary per Option A1).
- [x] (2026-12-05 15:40Z) Milestone 4: Added deterministic race, content/mtime consent-change, legacy-worker refusal, live-monitor refusal, post-barrier mailbox race, and `--interrupt` regressions across `mj-core`, `mj-worker`, `mj-checkpoint`, `mj-store`, `mj-session-runtime`, `mj-controller`, `mj-server`, `mj-cli`, and `mj-daemon`.


## Surprises & Discoveries

- Observation: `mj-worker/src/worker_runtime/util_mcp/monitor.rs` lines 199–225 remove a finished monitor from `s.monitors` and send `done_tx` before calling `s.deliver_wake(...)` in its retry loop. Because `s.monitors` and the worker's `RelayCell` use separate locks, even moving the remove after `deliver_wake` would still leave a race window between reading the monitor map and checking the relay.
  Evidence: `mj-worker/src/worker_runtime/util_mcp/monitor.rs:199-225` and `mj-worker/src/worker_runtime/util_mcp/mod.rs:41-74`.
- Observation: `mj-worker/src/relay/requests.rs` lines 598–637 already implement `RelayRequest::ReserveIdle`, which atomically inspects worker state and enters a `BeginCheckpoint` barrier in one serialized relay transaction. In addition, `mj-worker/src/worker_runtime/unix.rs` lines 5227, 5247–5258, and 5336 integrate `ReserveIdle` with Antigravity live background-task refresh (`ReserveIdleAntigravityCheck`) and bind the connection as the checkpoint barrier owner when `ordinal: Some(_)` is returned. Extending this same single-owner mechanism for `ReserveSuspendIdle` keeps Antigravity background checks and connection-owned barrier release intact without inventing a second barrier protocol.
  Evidence: `mj-worker/src/relay/requests.rs:598-637` and `mj-worker/src/worker_runtime/unix.rs:5227,5247-5258,5336`.
- Observation: `mj-checkpoint/src/snapshot.rs` lines 69–74 and 982–1009 compute `FileIdentity` from metadata only (Unix device, inode, length, and mtime nanoseconds; Windows creation time, length, and mtime), not file bytes. An in-place write of equal length with a restored mtime evades `UntrackedConsent::Shown` identity matching.
  Evidence: `mj-checkpoint/src/snapshot.rs:69-74,982-1009` and `mj-core/src/suspend_consent.rs:69`.
- Observation: `mj-controller/src/controller/lifecycle.rs` lines 611–645 call `prepare_checkpoint_stop` (which quiesces and stops the worker) before `check_origin_delta_preflight`. When untracked consent fails there, rollback restarts the worker, which cannot bring back killed child processes or monitors.
  Evidence: `mj-controller/src/controller/lifecycle.rs:540-583,611-645`.
- Observation: `mj-daemon/src/daemon/close.rs` lines 480–658 already run preflight, persist `Closing`, and immediately invoke `state.suspend_admitted(...)` inside one single admitted task, notifying the caller via `accepted.send_replace(Some(Ok(())))`. Acquiring the worker idle barrier before `preflight_origin_delta_suspension` and passing that same lease into `suspend_admitted` closes the acceptance-to-stop gap completely.
  Evidence: `mj-daemon/src/daemon/close.rs:480-658`.
- Observation: Current relay protocol version on `master` is `105` (`mj-core/src/relay.rs:283-284`). `RelayRequest` exhaustive method and minimum-protocol maps live at `mj-core/src/relay/protocol.rs:868-944` and `:952-1054`, with worker dispatch at `mj-worker/src/relay/requests.rs:159-720` and Unix filtered routes at `mj-worker/src/worker_runtime/unix.rs:4759,4854,5008`. `file_identity` in `mj-checkpoint/src/snapshot.rs:69-75,982-1009` is also called recursively over nested repositories (`:3122-3151`) and keep entries (`:111`), so content hashing must be scoped specifically to untracked files and symlink targets (and keep entries) rather than hashing entire nested repositories.
  Evidence: Call-site mapping at `f176580`.
- Observation: Upstream `.agents/plans/model-checked-move.md` Milestone V2 explicitly owns `#1758` (including the quota-Move `request_stop` barrier cut). Keeping this plan scoped to `#1765` avoids overlapping edits with Milestone V2 while keeping the worker reservation cut compatible with Milestone V2's follow-up.
  Evidence: `.agents/plans/model-checked-move.md` (Progress and Milestone V2 sections on `origin/master`).
- Observation: `BeginCheckpoint` can be accepted into `DurableRelay::snapshot.dispatches` before the dispatch loop sets `snapshot.checkpoint_barrier`. Fencing `register_monitor`, `finish_monitor_with_wake`, and `DeliverMailboxEvent` on `snapshot.checkpoint_barrier.is_some() || self.pending_checkpoint_barrier()` closes the acceptance-to-dispatch gap. Also, `RelayOperationalState::clear_context` is the harness capability flag (`supports_clear_context()`), whereas an active clear-context turn is tracked by `clear_context_started_at_ms`.
  Evidence: `mj-worker/src/relay/commands.rs:1624-1633`, `mj-worker/src/relay.rs:1424`.
- Observation: `mj-server/src/server/api/turns.rs:674` unconditionally called `backend.cancel_start(session_id)` before sending `ControllerAction::Suspend`, which would cancel queued API follow-up prompts in `RuntimeState::startup_prompts` (`mj-daemon/src/daemon/startup_followup.rs:36`) even when `consent.interrupt == false`.
  Evidence: `mj-server/src/server/api/turns.rs:674` and `mj-daemon/src/daemon/startup_followup.rs:36-47`.


## Decision Log

- Decision: Option A1 uses `Closing` and recovery invocation as the boundary after fresh admission; retries finish through controller recovery without repeating idle or queue admission. Accept the rare daemon-crash window between target `ACCEPTED` and worker stop: `resume_origin` finishes recovery without reacquiring fresh admission, and final snapshot capture still enforces content-backed `SnapshotRefused::Untracked` before workspace retirement.
  Date/Author: 2026-12-05 / user-approved.
- Decision: Option 3 simplifies the session actor by removing the two-phase `SealSuspendLease` (`CheckIdle` / `CommitClosing`) machinery altogether. Prompts submitted concurrently while a suspend lease is held remain queued in `deferred_submits` and either replay if suspend is refused or fail once the worker stops, accepting that narrow concurrent-submit window in exchange for simpler actor state; similarly, one-time mid-`Closing` upgrades carrying pre-`#1765` metadata `UntrackedConsent::Shown` fail closed with `SnapshotRefused::Untracked` rather than adding dual-format `FileIdentity` compatibility code.
  Date/Author: 2026-12-05 / user-approved.

- Decision: Track live and finishing `mj-util` monitors inside `DurableRelay`'s process-local runtime state (alongside `reviewer_admissions`), and retire a finished monitor while recording its final wake in one serialized relay mutation.
  Rationale: Monitors never outlive a worker process, so keeping their active set in process-local relay state requires no relay snapshot schema migration while making it structurally impossible for a monitor exit to leave a zero-monitor, zero-wake window against idle admission. It also automatically protects idle worker upgrades (`ReserveIdle`) from killing active monitors.
  Date/Author: 2026-12-05 / parent agent.
- Decision: Linearize daemon `mailbox_outbox` checks with worker `ReserveSuspendIdle` using a three-step protocol: check `mailbox_outbox` pending/uncertain rows before reservation, acquire worker `ReserveSuspendIdle` (which activates the `BeginCheckpoint` barrier and rejects further `DeliverMailboxEvent` RPCs), and re-check `mailbox_outbox` pending/uncertain rows after the barrier is active.
  Rationale: Any outbox message inserted before the barrier is either already on the worker (caught by `ReserveSuspendIdle`) or blocked from delivery by the active barrier (caught by the post-barrier `mailbox_outbox` re-check). Any message inserted after the post-barrier re-check cannot be delivered into the fenced worker and remains durably queued in `mailbox_outbox` for delivery on resume. This requires no new database lock or schema migration.
  Date/Author: 2026-12-05 / parent agent.
- Decision: Make `FileIdentity` for regular untracked files hash file contents with BLAKE3 (and symlink target bytes for symlinks), while keeping the existing serialized `FileIdentity` hex-string representation. Verify untracked consent under the held worker idle barrier before stopping the worker or persisting `Closing`.
  Rationale: Keeping the wire type unchanged preserves rolling compatibility with `SuspendConsent` and stored `closing_consent`, while content hashing catches same-size and restored-mtime edits. Checking consent under the worker idle barrier guarantees no worker turn or monitor can modify untracked files between verification and stop; external writers outside Mjolnir remain outside Mjolnir's process tree, and `take_final_checkpoint` keeps its final pre-capture consent check as a belt-and-suspenders guard.
  Date/Author: 2026-12-05 / parent agent.
- Decision: Add `interrupt: bool` to `SuspendConsent` with `#[serde(default, skip_serializing_if = "std::ops::Not::not")]`, expose `--interrupt` on `mj suspend`, keep `--discard-untracked` and `--abort-operation` orthogonal, and refuse non-interrupt suspend visibly against older workers that do not support `ReserveSuspendIdle`.
  Rationale: Omitting `interrupt` when `false` preserves wire and SQLite compatibility with `#[serde(deny_unknown_fields)]` on older daemons for ordinary suspends. Failing visibly against legacy workers without atomic suspend admission obeys the repository rule never to claim an atomic guarantee from a legacy observed-idle check, while telling the caller they can upgrade/restart the worker or pass `--interrupt`.
  Date/Author: 2026-12-05 / parent agent.
- Decision: Keep `#1758` (including quota-Move `request_stop` barrier cut) owned by `.agents/plans/model-checked-move.md` Milestone V2, and focus this ExecPlan on `#1765`.
  Rationale: Avoids competing edits on `mj-controller/src/controller/lifecycle.rs` quota-Move paths while delivering the full `#1765` user contract cleanly.
  Date/Author: 2026-12-05 / parent agent.
- Decision: Gate `backend.cancel_start(session_id)` in `mj-server/src/server/api/turns.rs:674` behind `consent.interrupt`, and refuse non-interrupt suspend in `mj-daemon/src/daemon/close.rs` if `startup_prompts` holds queued API follow-up prompts for the session. Set `interrupt: true` for explicit stop cascades (`close_orchestrator` and `SuspendInvocation::Parent`), keep `interrupt: false` default for `Standalone` and `Workspace`, and replay persisted `closing_consent.interrupt` during `Recovery`.
  Rationale: Prevents non-interrupt `mj suspend` from cancelling queued startup prompts ahead of admission while preserving existing stop semantics for explicit orchestrator close and parent-suspend child cascades.
  Date/Author: 2026-12-05 / parent agent.


## Outcomes & Retrospective

All four milestones are complete and validated across all affected workspace crates (`brokk-mj-core`, `brokk-mj-checkpoint`, `brokk-mj-store`, `brokk-mj-session-runtime`, `brokk-mj-worker-runtime`, `brokk-mj-controller`, `brokk-mj-daemon`, `brokk-mj-server`, `brokk-mj-client`, `brokk-mj-tui`, and `brokk-mjolnir`):

- Live `mj-util` monitors are registered inside `DurableRelay`'s process-local runtime state and retired atomically with their durable completion wake (`finish_monitor_with_wake`), eliminating the zero-monitor/zero-wake race window and also protecting idle worker upgrades (`ReserveIdle`).
- Relay protocol 106 (`RELAY_ATOMIC_SUSPEND_PROTOCOL`) adds `RelayRequest::ReserveSuspendIdle` and typed `SuspendBusyReason`, integrated with Antigravity authoritative background refresh via a single-decision `RefuseSuspend(reason)` path and connection-owned barrier release on disconnect.
- `SuspendConsent::interrupt` (`--interrupt`) is omitted on the wire when `false`, wired end to end through CLI/HTTP/dashboard/server/daemon, and gates server-side `cancel_start` so non-interrupt suspend never cancels queued startup prompts.
- Untracked files and `.mj/keep/` entries use streaming BLAKE3 content + mode / symlink-target fingerprints (`untracked_file_identity`) opened with `O_NOFOLLOW | O_NONBLOCK` on Unix so equal-length restored-mtime edits invalidate `UntrackedConsent::Shown`.
- Daemon suspend admission (`mj-daemon/src/daemon/close.rs`) checks `startup_prompts` and `mailbox_outbox` before and after acquiring `ReserveSuspendIdle`, runs untracked preflight under the held barrier before persisting `Closing` or stopping the worker, fails visibly against legacy pre-106 workers, hands the continuous barrier lease through normal, without-checkpoint, and borrower suspend paths, and treats persisted `Closing` / `Recovery` as the post-admission boundary (Option A1).

Remaining note: real-harness end-to-end tests of an idle non-interrupt suspend through a live ACP bridge depend on a live harness/provider login and are covered compositionally by real-relay worker tests (monitor/wake/turn/Antigravity/barrier invariants), real-Git checkpoint tests (content/mtime consent invalidation), and deterministic protocol-106 daemon stand-in tests (post-barrier mailbox race, untracked refusal without worker stop, live-monitor refusal, legacy refusal, and `--interrupt` orthogonality).


## Context and Orientation

Mjolnir splits responsibilities between a control-plane daemon (`mj-daemon` over `mj-controller` and `mj-session-runtime`) and one data-plane worker process per live session (`mj-worker`). The worker owns the AI harness process, the `mj-util` MCP server (which runs detached background shell monitors in `mj-worker/src/worker_runtime/util_mcp/monitor.rs`), and the durable relay (`DurableRelay` behind `RelayCell`, handling serialized commands, turns, queued prompts, mailbox events, and checkpoint barriers in `mj-worker/src/relay/`).

A suspend request enters through the CLI (`mj-cli/src/api_commands.rs::suspend` and `mj-cli/src/api_client.rs::suspend`), the HTTP API (`mj-server/src/server/api/routes.rs` and `mj-daemon/src/server_runtime/`), or internal callers such as workspace/parent suspension (`mj-daemon/src/daemon/close.rs`). Consent is represented by `SuspendConsent` in `mj-core/src/suspend_consent.rs`, which is persisted as JSON in SQLite `sessions.closing_consent` and decoded with `#[serde(deny_unknown_fields)]`. Untracked files and other blockers are inventoried on the target by `mj-checkpoint/src/snapshot.rs` (invoked directly for `LocalBare` targets and through `mj-worker/src/checkpoint.rs` for remote and container targets).

A "checkpoint barrier" (also called a close barrier, started by `RelayCommand::BeginCheckpoint`) is a connection-owned lock inside `DurableRelay`. While a barrier is active, the worker refuses new `DeliverMailboxEvent` deliveries with retryable `InvalidState`, holds queued prompts and dispatch transitions, and releases the barrier automatically if the holding connection disconnects without completing the barrier. `RelayRequest::ReserveIdle` in `mj-worker/src/relay/requests.rs` already demonstrates how the worker can inspect operational state and submit `BeginCheckpoint` atomically in a single relay lock acquisition.

A "live monitor" is a background shell command started via the `mj-util` MCP `monitor` tool (`mj-worker/src/worker_runtime/util_mcp/monitor.rs`). When a monitor emits stdout or exits, it calls `Service::deliver_wake` (`mj-worker/src/worker_runtime/util_mcp/mod.rs`), which writes a durable agent wake into `DurableRelay`. Because monitors live in `Service.monitors` behind a separate `Mutex` from `RelayCell`, and because a finishing monitor currently removes itself from `Service.monitors` before calling `deliver_wake`, suspend admission cannot safely observe monitors outside the relay lock.

The daemon also maintains a SQLite `mailbox_outbox` table (`mj-store/src/database/mailbox.rs`) for messages waiting to be delivered to a session worker. Rows with `accepted_at IS NULL` or unsettled uncertain peer/daemon delivery attempts represent undelivered mail that has not yet been acknowledged by the recipient worker.


## Plan of Work

Work proceeds in four independently verifiable milestones so every commit keeps tests passing and reviews small.

### Milestone 1: Worker-Owned Monitor Serialization and Atomic `ReserveSuspendIdle`

In `mj-worker/src/relay/` (specifically `DurableRelay` state in `mj-worker/src/relay/mod.rs` and request handling in `mj-worker/src/relay/requests.rs`), add a process-local `active_monitors: BTreeMap<String, String>` (mapping `task_id` to short description, matching `reviewer_admissions` in lifetime and non-persisted scope). Expose three serialized methods on `DurableRelay` / `RelayCell`: `register_monitor(task_id, description)` which refuses if `checkpoint_barrier` is active and otherwise inserts the monitor; `unregister_monitor(task_id)` which removes a stopped or cancelled monitor; and `finish_monitor_with_wake(task_id, wake_event)` which under the relay lock checks that no checkpoint barrier is blocking wake admission, atomically records the final `deliver_agent_wake` in the relay journal, and removes `task_id` from `active_monitors` in the same critical section (keeping `task_id` registered if delivery must retry so the monitor never vanishes ahead of its wake). Update `mj-worker/src/worker_runtime/util_mcp/monitor.rs` and `mod.rs` so `start` registers before spawning (rolling back on spawn error), explicit `stop` and shutdown cancellation unregister only after the process group exits, and normal or timed-out exit transitions through `finish_monitor_with_wake` before signalling `done_tx`.

Also include `!self.active_monitors.is_empty()` in `ReserveIdle` so idle worker replacement cannot kill active monitors either.

In `mj-core/src/relay/protocol.rs` (and `mj-core/src/relay.rs`), bump the relay protocol version constant (adding a named capability constant such as `RELAY_ATOMIC_SUSPEND_PROTOCOL`) and add a typed `SuspendBusyReason` enum (covering `LiveMonitor`, `BackgroundTask`, `UnknownBackgroundWork`, `RunningOrStartingTurn`, `QueuedPrompts`, `UndeliveredMailbox`, `ReviewInProgress`, and `ActiveCheckpointBarrier`, with human-readable display text) plus `RelayRequest::ReserveSuspendIdle { command_id: String }` and `RelayResponsePayload::SuspendReservation { ordinal: Option<u64>, refused: Option<SuspendBusyReason> }`. In `mj-worker/src/relay/requests.rs`, implement `ReserveSuspendIdle` in one serialized relay transaction: inspect `active_monitors`, `reviewer_admissions`, active/starting turns (active prompt, autonomous harness turn, in-flight prompt, armed retry/continuation if active), harness-managed background tasks (active background commands, native agents, agent terminals, or unknown background inventory—note that unlike `safe_to_replace`, `#1765` must refuse active background tasks unless explicitly cleared, and must treat unknown background inventory conservatively), queued prompts, pending/leased mailbox events, and pending agent wakes. If anything is active and the command ID was not already accepted as a `BeginCheckpoint`, return `SuspendReservation { ordinal: None, refused: Some(reason) }` without touching any worker state. Otherwise atomically submit `BeginCheckpoint` under `command_id` and return `SuspendReservation { ordinal: Some(ordinal), refused: None }`. Wire `RelayRequest::ReserveSuspendIdle` and `RelayResponsePayload::SuspendReservation { ordinal: Some(_), .. }` through `mj-worker/src/worker_runtime/unix.rs` (lines 5227, 5247–5258, 5336) and `mj-worker/src/worker_runtime/unix/dispatch.rs` (around line 2600) identically to `ReserveIdle` so Antigravity live background-task refresh runs before admission and the holding Unix socket owns and auto-releases the checkpoint barrier on disconnect.

### Milestone 2: Content-Backed Untracked Identity and Explicit `--interrupt` Contract

In `mj-checkpoint/src/snapshot.rs` (`file_identity` around lines 69–75, `hash_file_metadata` at lines 982–1009, and untracked inventory at lines 4444–4452), introduce a content-backed `untracked_file_identity` helper (used for untracked files and keep entries, while leaving recursive nested-repository directory metadata hashing at lines 3122–3151 fast and metadata-based): for regular files, hash the file's content bytes with BLAKE3 in fixed streaming chunks prefixed with file kind and Unix mode or Windows attributes so equal-length restored-mtime writes and mode/type swaps mismatch; for symlinks, hash the raw symlink target bytes from `read_link`. Preserve the existing `FileIdentity` hex-string type so wire formats and stored `closing_consent` remain compatible. Update any tests in `mj-checkpoint/src/snapshot.rs` that assert metadata-only behavior for untracked files, and add a test proving an equal-length in-place edit with restored mtime produces a different `FileIdentity`.

In `mj-core/src/suspend_consent.rs`, add `#[serde(default, skip_serializing_if = "std::ops::Not::not")] pub interrupt: bool` to `SuspendConsent`. Audit all `SuspendConsent` struct literals across `mj-cli`, `mj-client`, `mj-daemon`, `mj-server`, `mj-tui`, `mj-controller`, `mj-store`, and `mj-core`. In `mj-cli/src/api_commands.rs` (`SuspendArgs` and `suspend`) add `--interrupt` (documented clearly: stop active turns, monitors, or queued work instead of refusing; does not imply `--discard-untracked` or `--abort-operation`) and wire `consent.interrupt` through `mj-cli/src/api_client.rs:857-865`, `mj-cli/src/dashboard/actions.rs:80-104`, `mj-client/src/http/terminal_operations.rs`, and `mj-server/src/server/api/turns.rs:624-635,676-684`. Ensure `mj-cli/src/api_commands.rs::name_suspend_flags` formats the new precondition refusal cleanly so callers see the exact reason and `--interrupt` hint.

### Milestone 3: Linearized Daemon Admission and Continuous Barrier Handoff

In `mj-store/src/database/mailbox.rs`, expose a focused helper `session_has_undelivered_mailbox_events(session_id: &str) -> Result<bool>` (returning true if `mailbox_outbox` has any row for `session_id` with `accepted_at IS NULL` or an unsettled uncertain delivery attempt).

In `mj-session-runtime/src/session_manager/` and `mj-controller/src/controller/checkpoint/barrier.rs`, expose `reserve_suspend_idle(&self, command_id: &str) -> Result<Result<ControllerRelayLease, SuspendBusyReason>>` on the session manager / controller relay path. When the connected worker negotiates a protocol version below `RELAY_ATOMIC_SUSPEND_PROTOCOL`, return an explicit `Refusal::precondition` stating that the worker predates atomic suspend refusal and instructing the caller to restart/upgrade the worker or pass `--interrupt`.

In `mj-daemon/src/daemon/close.rs` (`start_suspend_session_origin`), when `!consent.interrupt` and the session is live (running, disconnected with live worker, or checkpointing; and also for `--history-only` / `--without-checkpoint` on live sessions, while allowing already-stopped/parked sessions without live workers):
1. Check `session_has_undelivered_mailbox_events(&session_id)` first; if true, refuse immediately with `Refusal::precondition("cannot suspend: session has undelivered mailbox events; retry later or pass --interrupt")`.
2. Acquire the worker barrier lease via `reserve_suspend_idle` (releasing automatically on drop if any later step fails before acceptance!). If refused, return `Refusal::precondition` naming the exact `SuspendBusyReason` and mentioning `--interrupt`.
3. Re-check `session_has_undelivered_mailbox_events(&session_id)` while holding the worker barrier lease. Because the barrier rejects new worker deliveries, any mail inserted concurrently is caught here; if true, drop the lease (releasing the barrier) and refuse with the same precondition message.
4. While STILL holding the worker barrier lease, run `controller.preflight_origin_delta_suspension(&session_id, &consent, &executor)` (verifying untracked files and blockers against `consent` using the content-backed `FileIdentity`). If untracked files changed since preflight or new untracked files exist without consent, drop the lease (worker stays completely alive and unharmed!) and return the existing refusal naming the changed paths.
5. Persist `SessionState::Closing` + `consent` + `accepted_origins` and record target acceptance as today, send `accepted.send_replace(Some(Ok(())))`, and pass the held `ControllerRelayLease` directly into `state.suspend_admitted(...)` -> `mj-controller/src/controller/lifecycle.rs::take_final_checkpoint(...)` so `prepare_checkpoint_stop` reuses that exact already-held barrier lease through final sync and stop with zero gap!
6. For `SuspendInvocation::Recovery` (after a daemon crash mid-close when `Closing` was already durably persisted), finish teardown without re-running fresh idle admission (Option A1, preserving content-backed `SnapshotRefused::Untracked` checks at final capture); parent-cascade and workspace-suspend call sites decide explicitly whether they pass `interrupt` (preserving parent-stop expectations where documented, and refusing live work when invoked non-destructively).

### Milestone 4: Deterministic Race Tests, Consent-Change Tests, and Isolated E2E Validation

Add focused tests (marking post-merge defect regressions with `// Hard-won: #1765: ...`):
1. In `mj-worker`: deterministic tests racing `mj-util` monitor exit + final wake against `ReserveSuspendIdle` (verifying zero gap: either monitor is still live and `ReserveSuspendIdle` refuses with `LiveMonitor`, or wake is already durable and `ReserveSuspendIdle` refuses with `UndeliveredMailbox`), plus refusal tests for running turn, queued prompt, background task, unknown background inventory, and monitor start refused while barrier is held.
2. In `mj-checkpoint`: test proving a same-length, restored-mtime edit to an untracked file changes its `FileIdentity` and causes `UntrackedConsent::Shown` verification to refuse.
3. In `mj-daemon` / `mj-controller`: integration tests proving non-interrupt suspend refuses synchronously on live monitor, running turn, queued prompt, daemon `mailbox_outbox` pending row (both before and racing into the barrier), changed untracked file (leaving worker alive and running!), and legacy pre-protocol worker; proving `--interrupt` succeeds on live work while still enforcing untracked consent; and proving rollback cleanly releases the worker barrier on failure.
4. Isolated `--instance` CLI end-to-end check exercising `mj suspend --session <id>` refusal with a live monitor vs `mj suspend --session <id> --interrupt`.


## Concrete Steps

Work in the repository root (`/home/jonathan/Projects/mjolnir/.mj/clones/17ef5c3e288b6fc62a26c1912d279cbe`). Run all builds and tests in the dev profile using `cargo` (workspace packages are prefixed with `brokk-`).

After Milestone 1:

    cargo test -p brokk-mj-core relay
    cargo test -p brokk-mj-worker-runtime monitor
    cargo test -p brokk-mj-worker-runtime reserve_suspend
    cargo clippy -p brokk-mj-core -p brokk-mj-worker-runtime --all-targets -- -D warnings

After Milestone 2:

    cargo test -p brokk-mj-checkpoint file_identity
    cargo test -p brokk-mj-core suspend_consent
    cargo test -p brokk-mj-cli suspend
    cargo clippy -p brokk-mj-checkpoint -p brokk-mj-core -p brokk-mj-client -p brokk-mj-server -p brokk-mj-cli --all-targets -- -D warnings

After Milestone 3 and Milestone 4:

    cargo test -p brokk-mj-store mailbox
    cargo test -p brokk-mj-controller suspend
    cargo test -p brokk-mj-daemon close
    cargo clippy -p brokk-mj-store -p brokk-mj-session-runtime -p brokk-mj-controller -p brokk-mj-daemon --all-targets -- -D warnings
    cargo fmt --all --check

Verify every filtered `cargo test` run executes non-zero tests and reports 0 failures.


## Validation and Acceptance

Milestone 1 is accepted when `ReserveSuspendIdle` refuses atomically with the exact `SuspendBusyReason` for live monitors, finishing monitors whose wake is pending, running/starting turns, background tasks, queued prompts, and undelivered worker mail; refuses new monitor starts while a barrier is held; and leaves worker state unchanged on refusal.

Milestone 2 is accepted when a same-size, restored-mtime edit to an untracked file fails `UntrackedConsent::Shown` matching, `SuspendConsent::default()` serializes identically to before (omitting `interrupt`), and `mj suspend --interrupt` wires `interrupt: true` end to end through the HTTP API.

Milestone 3 and Milestone 4 are accepted when `mj suspend --session <id>` (without `--interrupt`) refuses synchronously with a named reason on all four `#1765` conditions without writing `Closing` or stopping the worker, refuses visibly against legacy workers without atomic suspend support, succeeds cleanly when idle with matching consent using one continuous barrier lease through final capture and stop, and stops active work only when `--interrupt` is explicitly passed.


## Idempotence and Recovery

Every milestone is additive and safe to pause or retry. Because `ReserveSuspendIdle` holds a connection-owned `BeginCheckpoint` barrier, any daemon error or disconnect before final seal drops the connection and automatically releases the barrier on the worker, leaving the worker and its monitors unharmed. If the daemon crashes after persisting `Closing`, recovery finishes teardown using the persisted `sessions.closing_consent` without re-running fresh idle admission (Option A1), while final snapshot capture still enforces content-backed `SnapshotRefused::Untracked` before workspace retirement. No SQLite migration is required because `SuspendConsent::interrupt` defaults to `false` and is omitted when `false`.


## Artifacts and Notes

Reconnaissance evidence supporting this plan was gathered on `ad708d7c0`:

    mj-worker/src/worker_runtime/util_mcp/monitor.rs:199-225  (monitor removed before wake retry)
    mj-worker/src/relay/requests.rs:598-637                   (existing single-transaction ReserveIdle)
    mj-checkpoint/src/snapshot.rs:69-74,982-1009              (metadata-only FileIdentity)
    mj-core/src/suspend_consent.rs:148-163                    (SuspendConsent with deny_unknown_fields)
    mj-daemon/src/daemon/close.rs:480-658                     (sync acceptance channel -> suspend_admitted)
    mj-controller/src/controller/lifecycle.rs:611-645         (prepare_checkpoint_stop before consent check)


## Interfaces and Dependencies

No new crates or external dependencies are needed (`blake3` is already a dependency of `brokk-mj-checkpoint`).

In `mj-core/src/relay/protocol.rs` (and `mj-core/src/relay.rs`, bumping `RELAY_PROTOCOL_VERSION` from `105` to `106`):

    pub const RELAY_ATOMIC_SUSPEND_PROTOCOL: u32 = 106;

    #[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
    #[serde(tag = "kind", rename_all = "snake_case")]
    pub enum SuspendBusyReason {
        LiveMonitor { count: usize, description: Option<String> },
        BackgroundTask { detail: String },
        UnknownBackgroundWork,
        RunningOrStartingTurn,
        QueuedPrompts { count: usize },
        UndeliveredMailbox { count: usize },
        ReviewInProgress,
        ActiveCheckpointBarrier,
    }

    // New variants on RelayRequest and RelayResponsePayload:
    RelayRequest::ReserveSuspendIdle { command_id: String }
    RelayResponsePayload::SuspendReservation {
        ordinal: Option<u64>,
        refused: Option<SuspendBusyReason>,
    }

In `mj-core/src/suspend_consent.rs`:

    pub struct SuspendConsent {
        #[serde(default)]
        pub discard_untracked: UntrackedConsent,
        #[serde(default)]
        pub abort_operations: OperationConsent,
        #[serde(default)]
        pub without_checkpoint: bool,
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        pub confirm_no_checkpoint: bool,
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        pub history_only: bool,
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        pub interrupt: bool,
    }

In `mj-store/src/database/mailbox.rs`:

    pub fn session_has_undelivered_mailbox_events(session_id: &str) -> Result<bool>
