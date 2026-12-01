# Crash-only always-local colocated worker P2P messaging and clean daemon-down handling

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. This document must be maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

When the machine hosting the Mjolnir daemon goes down for a planned OS or hardware upgrade, or when the daemon crashes, active remote agent trees running on other hosts or inside containers currently stall. Although each worker process keeps running its current harness turn, every `send_message` call waits up to 110 seconds and fails with `status: "not_picked_up"`, finished children cannot deliver their completion reports back to their parent, and every daemon-only control-plane tool call (`spawn_worker`, `list_agents`, `close`, `fetch`, `mj-review`, and `mj-memory`) hangs for 60 to 110 seconds before failing with timeout text while leaving unexecuted requests queued in `subagents.json`. For Claude OAuth sessions, staged access tokens last 8 hours and the daemon refreshes them when fewer than 4 hours remain (`mj-accounts/src/claude_usage.rs:481-485`), so an active tree on a remote host can otherwise survive 4 to 8 hours without the daemon if steady-state parent-child coordination keeps flowing.

After this change, two user-visible capabilities work together with no explicit "enter/exit maintenance" ceremony. First, a parent session and its own borrowed sub-agent children (which share the same host or container and the same Mjolnir `instance_id`) always deliver `send_message` directly over sibling Unix `control.sock` sockets as an accelerator over the durable queue, and plain borrowed workers always handle `handback` and normal `"completed"` `SubagentFinished` notifications directly to their colocated parent while the daemon catches up asynchronously. Second, every worker tracks daemon queue-draining activity in a single presence state machine; after a 45-second grace period that keeps routine daemon upgrades on this host transparent, daemon-only APIs (`spawn_worker`, `list_agents`, `close`, `fetch`, `mj-review`, `mj-memory`, and non-local or parked `send_message`) fail fast and cleanly without leaving unclaimed ghost mutations queued behind. Whenever any call is refused because the daemon is not collecting this session's requests (or left with an unknown outcome because the daemon vanished after claiming it), the worker durably arms a coalesced notification and wakes the agent once via its own mailbox as soon as the daemon reconnects and resumes draining queues.

Known operational bounds: accelerated `send_message` requests remain in `subagents.json` until the daemon returns and drains them through `mailbox_outbox`, so a sender hits the 512-entry queue admission cap (`RELAY_RETRY_ID_RETENTION`) if it sends 512 unretired requests during a single outage. In addition, if a daemon host loses power while holding an already-admitted `ReserveIdle` checkpoint barrier on a remote worker over a half-open SSH connection, that barrier stays held until TCP keepalive releases the connection and that worker refuses peer mail until then (presence detection never releases checkpoint barriers). Finally, because always-local `SubagentFinished` wakes the parent in milliseconds on plain `"completed"` turns of borrowed workers, those notices omit daemon-only `pending_messages` and manual UI renames of `child_name`, and a parent calling `list_agents` immediately while the daemon is up can briefly observe `running` until the daemon's next sync catches up.

A human or test can verify the outcome on an isolated Mjolnir instance by spawning a borrowed child under a parent session, stopping or killing the daemon, and observing that the child completes Turn 1 (including `handback`) and wakes the parent locally, the parent sends a follow-up `send_message` locally and receives the Turn 2 completion while the daemon is still down, daemon-only calls (`spawn_worker`, `list_agents`, `request_review`, `search_history`) wait one 45-second grace period on the first outage call and then fail immediately on subsequent calls with structured `daemon_unavailable` responses and zero ghost executions for unclaimed requests, a simulated routine upgrade with a 30-second store-open delay causes zero spurious refusals, and restarting the daemon triggers exactly one coalesced mailbox wake on the parent with zero duplicate `SubagentFinished` notices and full `list_agents` visibility of the locally accelerated messages.

## Progress

- [x] (2026-11-30 12:10Z) Completed initial read-only reconnaissance across `mj-core`, `mj-worker`, `mj-worker-mcp`, `mj-worker-launch`, `mj-store`, `mj-session-runtime`, `mj-controller`, and `mj-daemon`.
- [x] (2026-11-30 12:15Z) Authored ExecPlan v1 in `.agents/plans/colocated-p2p-worker-messaging.md` and sent to peer reviewer session ("MJ Advisor") for review.
- [x] (2026-11-30 12:37Z) Received first review (14 findings), audited `SubagentFinishedReport` fields and code paths, and resolved the three user decisions (always-local `SubagentFinished`, parent and own borrowed children only with exact 32-char IDs and `instance_id`, and 45 s grace).
- [x] (2026-11-30 12:45Z) Authored ExecPlan v2 and sent to "MJ Advisor" for a second pass.
- [x] (2026-11-30 13:05Z) Received second-pass review (items A–F must-fix, G–P tightenings; reviewer confirmed no third pass needed once A–F are incorporated) and revised ExecPlan to v3 addressing all items A–P.
- [x] (2026-11-30 13:35Z) Milestone 1: Shared `mj-core` helpers (`mailbox_command_id`, `subagent_report_key`, `validate_handback_message`, `build_completed_worker_report`), relay protocol 101 (`SubmitPeerMailbox`, `ClaimSubagentRequests`, `SetReviewOpen`, `RecordLocalHandback`, `RecordLocalFinish`), `RelaySnapshot` schema revision 35 migration, single-mutex `submit_peer_mailbox` (with idempotent already-accepted bypass for lost-ACK retries even after barrier/hold/closing), and immutable `peer.json` launch staging (`oracle` derived from `SubagentKind::Oracle`, not `launch.oracle`). Validated across `brokk-mj-core` (763), `brokk-mj-store` (364), `brokk-mj-worker-launch` (8), `brokk-mj-worker-staging` (149), `brokk-mj-worker-runtime` (`submit_peer_mailbox` 5, snapshot 31, journal 84), workspace `--all-targets` check, clippy, and fmt.
- [x] (2026-11-30 14:35Z) Milestone 2: Safe `WaitForChange` EOF detection (`Ok([])` clean exit, `Ok(_)` protocol error), single `DaemonPresence` state machine (45 s grace, queue-draining + history replay presence, incident-based `daemon-return-notice.json` with post-stop park cleanup), durable per-request claims in `QueueState` claimed at `dispatch.rs` Pending-to-Executing, atomic unclaimed withdrawal ONLY when presence is unavailable, single-mutex `answered_without_ack` tracking to prevent 512-slot receipt leaks, structured `daemon_unavailable` and `daemon_unavailable_outcome_unknown` replies across `mj-agents`, `mj-review`, and `mj-memory`, and deletion of dead `not_picked_up`. Validated across `brokk-mj-worker-runtime` (1141 passed), `brokk-mj-worker-mcp` (51), `brokk-mj-session-runtime` (291), `brokk-mj-daemon` (686), `brokk-mj-controller` (597), `brokk-mj-core` (763), `brokk-mj-client` (98), workspace clippy, and fmt.
- [x] (2026-11-30 17:28Z) Milestone 3 (pushed at `8d60490dc`, CI green): Always-local `send_message` accelerator between parent and own borrowed children (`peer_client.rs`, exact 32-char IDs, `ownership.json` `instance_id` match, target-side single-mutex `SubmitPeerMailbox` with single-predecessor FIFO induction in `after_event_keys`, post-`#1717` `status: "accepted"` + `event_key` receipt shape, `PeerSubmitOutcome::ExplicitFallback { target_refused }` + `LostAck` resubmit with 15 s read timeout, durable `peer_mailbox_routed_requests` + `peer_delivery_unconfirmed` committed after `Hello >= 101` before writing `SubmitPeerMailbox`, strict mutual exclusion between `peer_send_in_flight` and `ClaimSubagentRequests` with atomic `peer_accepted_request_ids` claim replies, repeated-ID binding to stored queued requests, withdrawn-reclaim rejection, and non-spinning outage waits).
- [x] (2026-11-30 21:08Z) Milestone 4 (pushed at `af2aa9f25`): Daemon-published `SetReviewOpen` (`TurnReviewHost` serialized per-session sync with `failed_desired` gating and single-owner `TurnReviewHost::confirm_review_open` waiting until `SetReviewOpen(true)` commits), worker `pending_local_review_requests` in `QueueState`, always-local `handback` for plain borrowed workers (cached-result/queued retry guards, `originating_command_id` before gate, atomic relay-lock review-open + `RecordLocalHandback`, `complete_local` retirement past 512 calls, batched read-first sync into `#1717`'s `subagent_turn_handbacks`), atomic `WorkerRelay` reportability (`reporting.rs` turn-span + last-message tracker with Codex mid-turn `HarnessTurnStarted` handling, interrupted-turn reset, hot-event replay, and Antigravity/Kimi settle dispatch), always-local `"completed"` `SubagentFinished` (passing/pruning unconfirmed parent predecessors and journaling `LocalFinishReceipt` with `parent_accepted_ordinal`), already-accepted `mailbox_outbox` recording for confirmed clean local finishes (preserving `park_waits_for_parent_turn` and E2E outbox checks with zero duplicate pending rows), distinct `subagent_unanswered_correction_key(parent, child, identity)` for unanswered-message finishes on P2P-capable plain workers, and Checkpoint 2 follow-up skipping `queue_session_message_until_startup` when `peer_accepted` is true.
- [x] (2026-11-30 23:05Z) Milestone 5: Completed all three Round-4 P2 cleanups (dual-key + monotonic-ordinal guard in `mj-store/src/database/delegation.rs`, explicit ACP `message_id` segmentation and observed-start guard for autonomous settles in `mj-worker/src/relay/reporting.rs`), fixed the `SetReviewOpen` timing race across non-review-open `FakeManager` assertions in `mj-review-host/src/review_host/tests.rs` (20/20 clean), verified all four worker-level paused-time timing scenarios (`daemon_presence_` 18/18), added fast real-socket multi-component lifecycle tests (`colocated_lifecycle_tests`, 0.14 s), added and executed the real-process isolated-instance E2E test (`tests/e2e/colocated_p2p.py`, covering both clean `stop_daemon` and `SIGKILL` against real `mj` + `mj-worker` binaries, plus `tests/e2e/delegation.py --missing-child-cwd-only`), and validated all 10 affected workspace crates (4249+ passing tests), `cargo clippy --workspace --all-targets -- -D warnings`, and `cargo fmt --all -- --check`.

## Surprises & Discoveries

- Observation: `RelayExecutionState::Running` means a turn is executing; an idle live worker publishes `Idle` (`mj-core/src/relay/snapshot.rs:733-740`). `submit_command_inner` does not refuse relay-local `DeliverMailboxEvent` on `checkpoint_only` (`mj-worker/src/relay/commands.rs:1593-1606`) or `in_place_move_hold` (`commands.rs:3197-3205`).
  Evidence: Dedicated target-side `SubmitPeerMailbox` admitted atomically under the target's `WorkerRelay` mutex accepts `Idle | Running` and refuses `Closing`, `Closed`, `checkpoint_only`, `checkpoint_barrier`, `in_place_move_hold`, and missing `after_event_keys` in one decision.

- Observation: Adding `pending_waking_mailbox_events` to `quiet_at` would break in-place Move (when a waking `ReviewVerdict` or `SubagentFinished` arrives under `in_place_move_hold`, `safe_to_move` would reject the Move at `mj-controller/src/controller/move_session.rs:3871-3890`) and would block routine checkpoints on `checkpoint_only` workers indefinitely (`mj-controller/src/controller/checkpoint/latched.rs:474-488`), while disagreeing with `activity_state().is_idle()`.
  Evidence: Peer review v2 item C. `SubmitPeerMailbox` on an idle runnable worker already promotes its wake inside the submit, and accepted mail is journaled and promoted after restart without resubmission, so `quiet_at` must not be modified.

- Observation: Routine daemon restarts on the live host spend 7.6 s to 29.1 s opening SQLite plus 2 s to 3.5 s in recovery before launching relay actors and SSH connections (roughly 10–35 s total), and `SubagentQueueObserver` reconnect backs off up to 30 s (`RECONNECT_BACKOFF_CEILING`). Meanwhile, a healthy connected daemon can keep an unclaimed request waiting > 45 s behind the 32-wide default dispatch lane (`mj-daemon/src/daemon/delegation/dispatch.rs:80-148`), per-child send serialization, or 300 s recovery backoff.
  Evidence: Live restart logs and `dispatch.rs:80-148` verified in peer review v1/v2. A 45-second grace period applies ONLY when `DaemonPresence` says the link is disconnected or stale; an unclaimed request on a fresh healthy connection must keep today's 110 s waiting behavior so lane queueing is never misreported as downtime.

- Observation: During multi-page journal replay after a long outage, `StandaloneSession::sync_reads` (`mj-session-runtime/src/session_manager/standalone.rs:504-535`) sends only `Attach` (not `HistoryRequests`), and readiness/recovery probes send `Attach`/`WaitForChange` without draining queues. Also, remote SSH proxies stay connected up to ~2 hours after daemon-host power loss because `ServerAliveInterval` is client-side only.
  Evidence: Tracking queue presence on the connection that issued `PollSubagentQueue` (updating on its `PollSubagentQueue` and `WaitForChange` traffic) and history presence on ANY request on the connection that issued `HistoryRequests` ignores readiness probes, handles multi-page replay without false `mj-memory` refusals, and catches half-open SSH proxies within 45 s.

- Observation: `record_command_completed` promotes queued work *before* returning (`mj-worker/src/relay/commands.rs:2918-2924`), and a claimed mailbox wake leaves `pending_mailbox_events` when promoted (`mj-core/src/relay/snapshot/apply.rs:180-205, 622-624`). Checking `pending_mailbox_events` after `record_command_completed` returns would therefore falsely report Turn A while Turn B is already running. Additionally, `expected_continuation` is not a `RelaySnapshot` field (it is process-local inference, and managed children suppress turn classification synchronously).
  Evidence: Peer review v2 item B. Reportability must be computed and returned atomically inside the relay mutex during the completion transition itself (`record_command_completed` / autonomous settle), before the mutex releases.

- Observation: There is no automatic rollback to an older worker binary (worker replacement stops the old worker and starts the current binary on the root, and `mj-worker/src/relay.rs:862-910` already rejects newer snapshot schemas on manual downgrade). Meanwhile, updating two separate files (`subagents.json` and a sidecar) under one mutex is not crash-atomic, and relay-local commands like `SetReviewOpen` already persist cleanly in `RelaySnapshot` + `relay-journal/` through a snapshot schema bump.
  Evidence: Peer review v2 item F. Storing claims, `answered_without_ack`, `unconfirmed_send_order`, and `pending_local_review_requests` directly on `QueueState` in `subagents.json` (with `#[serde(default)]`) and storing `review_open`, `recorded_handbacks`, and `locally_reported_finishes` in `RelaySnapshot` (via relay-local journal commands + snapshot schema bump) gives true single-file crash atomicity and eliminates ad-hoc sidecar reconciliation.

- Observation: `SOCKET_IO_DEADLINE` is 2 seconds for frame I/O only, whereas the target worker syncs its relay journal to disk under the relay mutex before replying (`mj-worker/src/relay/journal.rs:1083-1101`). Treating a read timeout or post-write I/O error on `SubmitPeerMailbox` as a refusal would allow withdrawal of an already-accepted send and double delivery on retry.
  Evidence: Peer review v2 item D. Only an explicit refusal or pre-write connect failure permits withdrawal; after a timeout or post-write I/O error, the sender must resubmit the exact same `command_id` before deciding whether to withdraw.

- Observation: A completion receipt retires only when both `caller_acknowledged` and `daemon_acknowledged` contain `request_id` (`mj-worker/src/worker_runtime/subagents/replies.rs:66-123`). If the daemon completes an accelerated request before the sender records it as accelerated, or if `daemon_unavailable_outcome_unknown` answers with `acknowledgment_required: false`, receipts leak into the 512-slot admission bound (`subagents.rs:1365-1383`).
  Evidence: Peer review v2 item E. Deciding "who answered the caller" once under the `QueueState` mutex (returning an existing completion via the normal ack path, otherwise recording `answered_without_ack` atomically and transferring it to `caller_acknowledged` inside `complete()`) eliminates receipt leaks completely.

- Observation: Auditing `describe_mailbox_event` (`mj-core/src/mailbox.rs:606-687`) and `api.rs` (`3948-4000, 4145-4163, 4420-4457`) confirmed that for a plain `"completed"` borrowed-worker turn, `promptable`, error classification, and `parked` are never set, failed deliveries already have independent notices, `HoldFollowUp` only runs on `HandbackReminder` turns (`mj-core/src/subagent.rs:1762-1793`), and `mailbox_unanswered` only triggers on an empty unanswered `carries_mailbox_wake` turn (which the worker detects and defers). `InputProgress::from_snapshot` skips `via=mailbox,status=queued` completions (`subagent_input.rs:990-1047`) and `list_agents` reads `mailbox_outbox`.
  Evidence: Keeping `SendMessage` durable in `requests` so the daemon's normal handler writes `mailbox_outbox` preserves `list_agents` completely, while always-local `"completed"` `SubagentFinished` preserves all consequential finish semantics.

## Decision Log

- Decision: Make colocated P2P crash-only and always-local for both `send_message` (as an accelerator over durable `requests`) and plain borrowed-worker `handback` / normal `"completed"` `SubagentFinished`, with no explicit enter/exit maintenance mode.
  Rationale: Always-local avoids a 45-second stall on child completions at the start of an outage and keeps one hot code path exercised on every normal run. The user explicitly confirmed always-local `SubagentFinished` after auditing that only `pending_messages`, manual UI renames of `child_name`, and brief `list_agents` sync lag while the daemon catches up over SSH are traded away.
  Date/Author: 2026-11-30 / User and Parent Agent.

- Decision: Restrict v1 colocated P2P to a parent and its own borrowed children (both directions), using exact 32-character hex IDs and matching `instance_id` from `ownership.json`.
  Rationale: Eliminates cross-instance collisions in shared bare-host worker directories, stale/orphaned sockets, dynamic top-level session title drift, and global prefix-ambiguity mismatches.
  Date/Author: 2026-11-30 / User and Parent Agent.

- Decision: Set `DAEMON_UNAVAILABLE_GRACE = 45 seconds`, and withdraw unclaimed requests ONLY when `DaemonPresence` reports the link unavailable (never on a fresh connected link).
  Rationale: Live restarts on this host take 10–35 s and observer reconnect backs off to 30 s, so 45 s keeps upgrades transparent. Never withdrawing on a fresh connected link ensures requests queued behind the daemon's 32-wide dispatch lane, per-child send serialization, or 300 s recovery backoff are never spuriously refused.
  Date/Author: 2026-11-30 / User and Parent Agent (incorporating peer review v2 item A).

- Decision: Keep `list_agents` daemon-only, failing cleanly with `daemon_unavailable` when the daemon is not collecting requests.
  Rationale: Avoids misleading partial views of parked/remote/failed children; parents already hold child IDs from `spawn_worker` and receive `SubagentFinished` wakes directly.
  Date/Author: 2026-11-30 / User and Parent Agent.

- Decision: Add protocol-101 target-side `RelayRequest::SubmitPeerMailbox` (without modifying `quiet_at`) and keep `SendMessage` durable in `QueueState.requests` as an accelerator, passing ONLY unconfirmed predecessor keys in `after_event_keys` (on both `SendMessage` and `SubagentFinished`) and resubmitting the same `command_id` on lost target ACK before any withdrawal.
  Rationale: Single-mutex target admission fixes the `Idle`-worker bug and two-snapshot race without breaking in-place Move or checkpoint-only workers via `quiet_at`. Tracking only unconfirmed predecessors prevents 512-key eviction from permanently stalling a child after long parent sessions, prevents `SubagentFinished` from overtaking a child's own earlier message, and falls back to the daemon if > 16 unconfirmed predecessors accumulate instead of dropping ordering. Resubmitting on lost ACK prevents double delivery after slow target `fsync`.
  Date/Author: 2026-11-30 / Parent Agent (incorporating peer review v2 items C, D, and G).

- Decision: Store queue P2P state (`claimed_requests`, `answered_without_ack`, `unconfirmed_send_order`, `pending_local_review_requests`) directly on `QueueState` in `subagents.json` with `#[serde(default)]`, and store relay P2P state (`review_open`, `recorded_handbacks`, `locally_reported_finishes`) directly in `RelaySnapshot` via relay-local journal commands and a snapshot schema bump; drop `daemon_protocol` from `peer.json`.
  Rationale: Gives single-file crash atomicity for both the subagent queue and the relay state (no non-atomic two-file updates), matches how relay-local commands actually persist in Mjolnir, avoids dead fields (`daemon_protocol` can never be < 101 on a protocol-101 worker), and relies on the fact that worker replacement never automatically rolls back to an older binary.
  Date/Author: 2026-11-30 / Parent Agent (incorporating peer review v2 items E, F, and K).

- Decision: Place `ClaimSubagentRequests` at the single `Pending -> Executing` transition in `mj-daemon/src/daemon/delegation/dispatch.rs:123-133`, persist the claim before replying, and handle `answered_without_ack` atomically under the `QueueState` mutex when answering any caller without acknowledgement.
  Rationale: Covers non-durable tools (`ListAgents`) as well as durable tools, guarantees claimed requests survive worker restarts and retries, and prevents receipt leaks into the 512-slot admission cap on both fast daemon races and `daemon_unavailable_outcome_unknown` replies.
  Date/Author: 2026-11-30 / Parent Agent (incorporating peer review v2 items E and J).

- Decision: Compute local-finish reportability atomically inside the `WorkerRelay` mutex at `record_command_completed` / autonomous settle, publish `SetReviewOpen` from `TurnReviewHost` (applying `SetReviewOpen { open: true }` before completing a `RequestReview` that opened a review), and suppress daemon duplicate notices ONLY when `locally_reported_finishes` matches `completed_ordinal` AND the daemon's own computed state for that span is `"completed"`.
  Rationale: Prevents reporting Turn A after Turn B was already promoted inside `record_command_completed`, closes the `RequestReview`→`handback` gap without sticking on refused reviews, and allows a daemon correction notice if the daemon classifies the turn differently.
  Date/Author: 2026-11-30 / Parent Agent (incorporating peer review v2 items B, H, and I).

## Outcomes & Retrospective

All five milestones are implemented, reviewed, and verified end to end.

- **Shipped capabilities:**
  - Relay protocol **101** (`RELAY_COLOCATED_P2P_PROTOCOL`) and `RelaySnapshot` schema revision **35** add single-mutex `SubmitPeerMailbox` (with idempotent already-accepted bypass and `after_event_keys` FIFO-induction predecessor checks), durable `ClaimSubagentRequests` (returning atomic `peer_accepted_request_ids`), and relay-local journaled `SetReviewOpen`, `RecordLocalHandback`, and `RecordLocalFinish` (carrying `parent_accepted_ordinal`), plus immutable `{worker_root}/peer.json` staged alongside `ownership.json`.
  - Worker `DaemonPresence` (45 s grace) tracks queue-draining and history-replay liveness without false positives on routine ~30 s restarts or healthy busy lanes, withdraws unclaimed requests only when unavailable, returns structured `daemon_unavailable` / `daemon_unavailable_outcome_unknown` replies across `mj-agents`, `mj-review`, and `mj-memory`, and fires one coalesced mailbox wake via `daemon-return-notice.json` once the daemon resumes draining queues.
  - Always-local `send_message` acceleration (`peer_client.rs`) delivers parent ↔ own borrowed-child messages (exact 32-char IDs, matching `instance_id`) directly over sibling `control.sock`s while leaving requests durable in `QueueState.requests` for daemon `mailbox_outbox` catch-up and Layer-1 `command_id` deduplication, with strict mutual exclusion against `ClaimSubagentRequests` and lost-ACK resubmission.
  - Always-local plain borrowed-worker `handback` and `"completed"` `SubagentFinished` (`reporting.rs`, `TurnReviewHost` serialized `SetReviewOpen` + `confirm_review_open`) keep multi-turn child loops flowing while the daemon is down, while daemon reconciliation records confirmed clean local finishes as already-accepted `mailbox_outbox` rows (preserving `park_waits_for_parent_turn`, `SubagentRecord`'s `deny_unknown_fields` contract, and E2E outbox checks with zero pending duplicates) and routes unanswered-message finishes for P2P-capable plain workers under `subagent_unanswered_correction_key(parent, child, identity)`.
- **Key lessons from implementation & review:**
  - Recording confirmed clean local finishes as already-accepted `mailbox_outbox` rows (with `report.message_deliveries` cleared so `failures_listed_in_reports` stays accurate) turned out strictly cleaner than skipping outbox writes: it simultaneously satisfied `park_waits_for_parent_turn`, preserved `tests/e2e/delegation.py` / `handback_facts.py` / `parent_report_notifications.py` outbox expectations, and avoided adding any persisted field to `SubagentRecord` (`deny_unknown_fields`).
  - Deriving `subagent_unanswered_correction_key` solely from `(parent, child, identity)` let `load_report_mail` probe the exact correction and standard keys for the current finish without cross-turn fallback queries, and using it whenever a P2P-capable plain worker finishes with unanswered messages closed the peer-vs-daemon race even before `LocalFinishReceipt` arrives at the daemon.
  - Adding asynchronous `SetReviewOpen` publications surfaced direct `manager.requests.recv()` calls in `mj-review-host` tests on CI; routing those assertions through `FakeManager::try_next` / `next_non_review_open` eliminated the flake permanently.
- **Validation summary:**
  - All 10 affected workspace crates (`brokk-mj-core`, `brokk-mj-store`, `brokk-mj-worker-launch`, `brokk-mj-worker-staging`, `brokk-mj-worker-mcp`, `brokk-mj-worker-runtime`, `brokk-mj-session-runtime`, `brokk-mj-review-host`, `brokk-mj-controller`, `brokk-mj-daemon`), 4249+ passing unit/integration tests including 18/18 paused-time `daemon_presence_` tests, fast real-socket `colocated_lifecycle_tests`, and 20/20 `a_reviewer_child_starts_without_taking_its_parents_reviewer_lease`.
  - Real-process isolated-instance E2E `tests/e2e/colocated_p2p.py` passed consecutively against real `mj` + `mj-worker` binaries covering both clean daemon stop and real `SIGKILL`, plus `tests/e2e/delegation.py --missing-child-cwd-only`.
  - `cargo clippy --workspace --all-targets -- -D warnings` and `cargo fmt --all -- --check` clean.
- **Accepted trade-offs / residual limits:**
  - Concurrent human-initiated `/review` / `POST /review` racing a remote child's local `handback` before asynchronous `SetReviewOpen(true)` arrives remains an accepted narrow race (daemon `has_open_review` still blocks premature child settling/parking).
  - Unretired accelerated `send_message` requests during a single continuous outage remain bounded by the existing 512-slot `RELAY_RETRY_ID_RETENTION` queue cap, and an already-admitted `ReserveIdle` barrier over a half-open SSH proxy holds until TCP keepalive closes the link.

## Context and Orientation

Mjolnir separates control plane from data plane. The daemon (`mj-daemon`, over `mj-controller`, `mj-session-runtime`, and `mj-store`) is the control plane: it owns SQLite (`mj.sqlite3`), session lifecycle operations, credential refresh, quota selection, review hosting (`mj-review-host`), and the HTTP API for TUI/CLI/Web clients. Each active session runs a worker process (`mj-worker`, launched by `mj-worker-launch` and `mj-worker-staging`) on the target machine or inside the session's container; the worker is the data plane and owns the AI harness process, the durable relay journal (`relay-state.json` and `relay-journal/`), and local MCP queues.

Workers never listen on TCP ports and never dial the daemon over HTTP. Every worker binds two owner-only Unix domain sockets inside its worker root directory (`{worker_root}`): `control.sock` (`mj-worker/src/worker_runtime/unix.rs`), speaking line-delimited JSON relay envelopes (`RelayRequestEnvelope` / `RelayResponseEnvelope` in `mj-core/src/relay/protocol.rs`, currently `RELAY_PROTOCOL_VERSION = 100`, where non-`Hello` frames must exactly equal the worker's `RELAY_PROTOCOL_VERSION`), and `subagents.sock` (`mj-worker/src/worker_runtime/subagents.rs`), which `mj-worker-mcp` (`mj-worker-mcp/src/subagent_mcp.rs`) dials for `mj-agents` and `mj-review` tool calls. The `mj-memory` stdio bridge (`mj-worker-mcp/src/memory_mcp.rs` and `memory_mcp/history.rs`) dials `control.sock` directly with `RelayRequest::HistoryQuery`.

For every target variant that supports borrowed sub-agent children (`LocalBare`, `LocalPodman`, `LocalDocker`, `AppleContainer`, `SshPodman`, `SshDocker`, `SshAppleContainer`, `SshNitro`, `SshHostBare`, and `SshBare`), a parent session and its borrowed children execute under the same OS user in the same host or container, with sibling worker roots under `worker_root.parent()` (`/var/lib/hel/workers/{session_id}` inside containers; `{data_root}/workers/{session_id}` or `.local/share/hel/workers/{session_id}` on bare hosts). Each worker root holds `ownership.json` (`WorkerOwnership`, version 3, `mj-core/src/worker_launch.rs:81-98`) containing `instance_id` alongside `launch.json` (`WorkerLaunchConfig`, `deny_unknown_fields`). Parking (`mj-controller/src/controller/subagent_park.rs`) stops the worker process and unlinks `control.sock` while keeping `{worker_root}` on disk; closing a borrowed child deletes `{worker_root}` (`mj-targets/src/targets/cleanup.rs`).

A mailbox event (`MailboxEvent`, `mj-core/src/mailbox.rs`) is delivered via `RelayCommand::DeliverMailboxEvent { event }`. The daemon hashes `event.key` into a deterministic `command_id` (`"mailbox-" + hex(SHA-256(event.key))`, `mj-store/src/mailbox_outbox.rs:54-63`). Inside `mj-worker/src/relay/commands.rs:1125-1246`, `WorkerRelay::submit_command_inner` serializes callers under the relay mutex and deduplicates first by `command_id` against `handled_commands` (returning the exact original `accepted_ordinal`), and second by `event.key` against `pending_mailbox_events`, active hook leases, and the last 512 `delivered_mailbox_event_keys` (`RELAY_RETRY_ID_RETENTION`, returning `snapshot.latest_ordinal`). `RelayExecutionState` (`mj-core/src/relay/snapshot.rs:733-740`) has four variants: `Idle` (live, no turn running), `Running` (turn executing), `Closing`, and `Closed`. When the daemon parks or checkpoints a worker, it sends `ReserveIdle`, which sets `snapshot.checkpoint_barrier`, after which `submit_command_inner` refuses `DeliverMailboxEvent` with retryable `InvalidState` (`commands.rs:1481-1490`).

On the daemon side, two long-lived connections talk to a healthy worker's `control.sock`: the session control actor (`mj-session-runtime/src/session_manager/standalone.rs`), which pipelines `HistoryRequests` and `Attach` every 150 ms when busy or every 2 s to 10 s when quiet (and sends `Attach`-only pages during multi-page replay), and the delegation queue observer (`mj-session-runtime/src/session_manager/subagent_queue.rs`), which runs on every active session and alternates immediate `PollSubagentQueue` diffs (`mj-worker/src/worker_runtime/subagents/feed.rs`) with blocking `WaitForChange` holds of up to 10 seconds (`RELAY_CHANGE_WAIT_BOUND`). Separate short-lived readiness and recovery connections (`mj-session-runtime/src/readiness.rs`, `mj-controller/src/controller/recovery_scan.rs`) send `Attach` and `WaitForChange` without draining queues. Note also that before granting any relay lifecycle lease (such as Move, Suspend, or a latched Checkpoint), `SessionActor` (`mj-session-runtime/src/session_manager/actor.rs:1649-1667`) stops and joins the queue observer while the harness may still be mid-turn; if such a lifecycle lease runs longer than 45 seconds (for example, a large workspace transfer during Move), the queue observer is stopped for that duration.

When a child completes a turn, `mj-worker/src/work_facts.rs:530-568` captures process and Git worktree observations (`WorkFacts`) into `RelayCommandOutcome::Prompt { work_facts }` (or `SettledHarnessTurn.work_facts` for autonomous harness turns). Turn projection (`mj-transcript/src/projection/observation.rs:32-62, 381-491, 929-1000`) sets `turn_start_position` to `CommandStarted`'s ordinal for normal turns, the steer event's ordinal for steered turns, and `autonomous.start_ordinal` for autonomous turns (`command_id = harness_turn_id(start_ordinal)`). Handbacks match turns through `report_answers` (`mj-core/src/subagent.rs:1507-1529`), comparing `carried_command` (stripping `auto-continue-restart-N-` prefixes). Review open-ness is owned by `TurnReviewHost` (`mj-review-host/src/review_host/state.rs:91-105`), mapped by `RuntimeState::child_review` to `ChildReview::{Open, Closed, Unknown}`.

## Plan of Work

The work proceeds in five additive, independently verifiable milestones. Milestones 1 and 2 form the first clean checkpoint (delivering protocol 101, target-side admission, `peer.json`, safe `WaitForChange` EOF, 45 s `DaemonPresence`, durable per-request claims, fast clean `daemon_unavailable` / `daemon_unavailable_outcome_unknown` refusals, and coalesced daemon-return wakes) before Milestones 3 and 4 layer on colocated `send_message` acceleration and always-local `handback` / `SubagentFinished`.

### Milestone 1: Shared `mj-core` helpers, relay protocol 101, `RelaySnapshot` schema bump, `SubmitPeerMailbox`, and `peer.json` staging

At the end of this milestone, `mj-core` owns deterministic mailbox command IDs, `SubagentFinished` event keys, handback validation, and completed-worker `SubagentFinishedReport` assembly; relay protocol 101 adds `SubmitPeerMailbox`, `ClaimSubagentRequests`, and relay-local journal commands (`SetReviewOpen`, `RecordLocalHandback`, `RecordLocalFinish`) applied into `RelaySnapshot` with a clean relay snapshot schema bump; `SubmitPeerMailbox` makes all peer admission and predecessor-ordering checks atomically under the target's `WorkerRelay` mutex (without touching `quiet_at`); and every newly launched or unparked session stages an immutable `{worker_root}/peer.json` alongside `launch.json` and `ownership.json`.

Move `mailbox_command_id(event_key: &str) -> String` from `mj-store/src/mailbox_outbox.rs:54-63` into `mj-core/src/mailbox.rs` and re-export it in `mj-store/src/mailbox_outbox.rs`. Add `parent_message_event_key(request_id: &str) -> String` (`format!("subagent-message-{request_id}")`) and `session_message_event_key(request_id: &str) -> String` (`format!("session-message-{request_id}")`) in `mj-core/src/mailbox.rs`, and update `mj-daemon/src/server_runtime/api/subagent_input.rs` (`lines 188, 597`) to call them. Move `subagent_report_key(parent, child, identity)` from `mj-store/src/database/delegation.rs:487-498` into `mj-core/src/subagent.rs` and re-export it in `mj-store`.

In `mj-core/src/subagent.rs`, extract `validate_handback_message(kind: SubagentKind, message: &str) -> Result<()>` using the exact checks and error text from `mj-daemon/src/server_runtime/api.rs:2118-2165`, and update `api.rs` to call it. Define `LocalFinishReceipt { completed_ordinal: u64, command_id: String, event_key: String, identity: SubagentFinishIdentity }` and `build_completed_worker_report` applying `bounded_report` (`MAX_HANDBACK_CHARS = 4_000`) with `state: "completed"`, `finished: true`, `parked: None`, `promptable: None`, `facts: Some(facts)`, and `report_source` (`"handback"` or `"last_message"`), updating `api.rs` (`wait_agent_entry` / `reconcile_children`) to call it for plain completed worker entries before overlaying daemon-only annotations.

In `mj-core/src/relay.rs`, add `pub const RELAY_COLOCATED_P2P_PROTOCOL: u32 = 101;` and set `RELAY_PROTOCOL_VERSION = RELAY_COLOCATED_P2P_PROTOCOL`. Bump the relay snapshot schema version (`RELAY_SNAPSHOT_SCHEMA_VERSION` / migration in `mj-worker/src/relay.rs` so existing older `relay-state.json` files migrate forward cleanly with empty defaults while manual downgrades still fail closed as designed). In `mj-core/src/relay/protocol.rs`, add `RelayRequest::SubmitPeerMailbox { command_id, event, after_event_keys }` returning `RelayResponsePayload::PeerMailboxAccepted { command_id, ordinal, mailbox_delivery }`, and `RelayRequest::ClaimSubagentRequests { request_ids }` returning `RelayResponsePayload::SubagentRequestsClaimed { claimed }`. In `mj-core/src/relay/snapshot.rs`, add three relay-local `RelayCommand` variants (`is_relay_local() == true`, `minimum_protocol() == RELAY_COLOCATED_P2P_PROTOCOL`): `SetReviewOpen { open: bool }`, `RecordLocalHandback { handback: SubagentHandback }`, and `RecordLocalFinish { receipt: LocalFinishReceipt }`. Apply them inside `mj-core/src/relay/snapshot/apply.rs` onto three defaulted fields of `RelaySnapshot` (and mirror them onto `RelayOperationalState`): `review_open: bool`, `recorded_handbacks: Vec<SubagentHandback>` (bounded to the last 32 distinct `carried_command` entries, ignoring duplicates matching `report_answers`), and `locally_reported_finishes: Vec<LocalFinishReceipt>` (bounded to the last 32 distinct `completed_ordinal` entries). Because these are journaled relay-local commands applied into `RelaySnapshot`, persistence is single-file crash-atomic through the existing relay journal and snapshot mechanism with zero extra relay sidecar files. Do NOT modify `quiet_at` or `ActivityFacts`.

Implement `WorkerRelay::submit_peer_mailbox` in `mj-worker/src/relay/commands.rs` under the single relay mutex: refuse with `InvalidState` (`retryable: false`) if `self.checkpoint_only`, if `!matches!(self.snapshot.execution, RelayExecutionState::Idle | RelayExecutionState::Running)`, or if a close barrier or context clear is pending; refuse with `InvalidState` (`retryable: true`) if `self.snapshot.checkpoint_barrier.is_some()`, if `self.snapshot.in_place_move_hold.is_some()`, or if any key in `after_event_keys` is absent from `pending_mailbox_events`, `delivered_mailbox_event_keys`, active `mailbox_hook_lease`, and `handled_commands` (checked via `mailbox_command_id(key)`). Otherwise verify `event.body.minimum_relay_protocol() <= RELAY_PROTOCOL_VERSION`, invoke `submit_command_inner(&command_id, RelayCommand::DeliverMailboxEvent { event }, false)`, and return `PeerMailboxAccepted { command_id, ordinal, mailbox_delivery: self.operational_state().mailbox_delivery }`. Wire `RelayRequest::SubmitPeerMailbox` in `mj-worker/src/relay/requests.rs` and `mj-worker/src/worker_runtime/unix.rs`.

In `mj-core/src/worker_launch.rs`, define `pub const WORKER_PEER_FILE: &str = "peer.json"` and `WorkerPeerInfo { session_id, parent_session_id, subagent_kind, orchestrator, oracle, task_name, report_dir }` (no `deny_unknown_fields`, no dead `daemon_protocol` field because a protocol-101 worker can only be attached by a protocol-101 daemon). Write `{worker_root}/peer.json` with `0o600` permissions in `mj-worker-launch/src/worker_launch.rs` beside `ownership.json` and `launch.json` (and copy it during staging in `mj-worker-staging` wherever `ownership.json` is staged) on every session launch and unpark. `peer.json` is immutable for a session's lifetime and untouched by in-place `launch.json` rewrites (`dispatch.rs:1148-1152`, `reload_commit.rs:321-322`).

Verify Milestone 1 with behavioral tests in `mj-worker` proving: `SubmitPeerMailbox` admits both `Idle` and `Running` workers (returning `mailbox_delivery`), refuses `Closing`, `Closed`, `checkpoint_only`, `checkpoint_barrier`, `in_place_move_hold`, and missing `after_event_keys` under one mutex, and existing `RelaySnapshot` files migrate forward cleanly with empty P2P defaults.

### Milestone 2: Safe `WaitForChange` EOF, single `DaemonPresence` state machine, durable claims in `QueueState`, atomic unclaimed withdrawal, clean `daemon_unavailable` / `outcome_unknown` replies, and coalesced daemon-return wake

At the end of this milestone, workers detect clean/crash EOF immediately inside `WaitForChange`, track daemon queue-draining and history-draining health in one state machine with a 45-second grace period (keeping 10–35 s upgrades transparent and catching half-open SSH proxies within 45 s), claim requests durably in `QueueState` at daemon execution start, withdraw unclaimed requests ONLY when presence is unavailable, prevent 512-slot receipt leaks via single-mutex `answered_without_ack` tracking, return clear `daemon_unavailable` or `daemon_unavailable_outcome_unknown` errors across `mj-agents`, `mj-review`, and `mj-memory`, delete the dead `not_picked_up` branch, and deliver one coalesced mailbox wake per incident when the daemon resumes draining queues.

First, update `WaitForChange` in `mj-worker/src/worker_runtime/unix.rs:3999-4028` to select between `wait_for_change(...).await` and `reader.fill_buf()` using the strict pattern from `unix.rs:4347-4350`: on `Ok([])`, return `Ok(())` without writing a wait response; on `Ok(_)`, fail the connection with `bail!("protocol error: received a request before the wait_for_change response")`; on `Err(error)`, return `Err(error.into())`.

Second, create `mj-worker/src/worker_runtime/daemon_presence.rs` implementing a single `DaemonPresence` state machine behind one `Mutex<PresenceInner>` plus a `tokio::sync::watch` channel, shared across `ConnectionRuntime`, `SubagentEndpoint`, `HistoryEndpoint`, and the connection dispatcher. Define `pub const DAEMON_UNAVAILABLE_GRACE: Duration = Duration::from_secs(45)` (commenting that live host routine restarts take 10–35 s including 7.6–29.1 s store open + 2–3.5 s recovery + SSH connect, and `RECONNECT_BACKOFF_CEILING` is 30 s). Inside `PresenceInner`:
- `queue_link: QueueLinkState`, an explicit enum: `QueueLinkState::Active { connection_id: u64, last_contact: Instant }` or `QueueLinkState::Disconnected { since: Instant }` (initialized to `Disconnected { since: worker_started_at }`). A connection enters `Active` ONLY when it executes `PollSubagentQueue` (never on `Attach` or `WaitForChange` from readiness or recovery probes!), refreshes `last_contact = Instant::now()` on every `PollSubagentQueue` and every `WaitForChange` start/completion on that `connection_id`, and transitions to `Disconnected { since: Instant::now() }` via an RAII drop guard when that `connection_id` exits.
- `history_link: HistoryLinkState`: `HistoryLinkState::Active { connection_id: u64, last_contact: Instant }` or `HistoryLinkState::Disconnected { since: Instant }` (initialized to `Disconnected { since: worker_started_at }`). A connection enters `Active` when it executes `HistoryRequests`, and refreshes `last_contact = Instant::now()` on **any** request (`HistoryRequests`, `Attach`, `CompleteHistoryRequest`, etc.) on that `connection_id` so multi-page `Attach` replay after a long outage never falsely refuses `mj-memory`; its RAII drop guard transitions to `Disconnected { since: Instant::now() }` on close.
- `is_queue_unavailable_now()` is true iff `QueueLinkState::Disconnected { since }` has `since.elapsed() >= DAEMON_UNAVAILABLE_GRACE` OR `QueueLinkState::Active { last_contact, .. }` has `last_contact.elapsed() >= DAEMON_UNAVAILABLE_GRACE` (catching half-open SSH proxies within 45 s since a healthy observer completes `WaitForChange` at most every 10 s). `is_history_unavailable_now()` follows the identical rule on `history_link` (healthy `sync_reads` sends `Attach`/`HistoryRequests` at most every 10 s).

Third, manage `{worker_root}/daemon-return-notice.json` (`DaemonReturnNotice { incident_id, armed_at_ms, blocked_tools, needs_subagent_queue, needs_history_queue }`) under the exact same `DaemonPresence` mutex. Arming happens inside the same lock acquisition that confirms unavailability (merging `tool_name` and `needs_*` into the active incident, or starting a new incident with `incident_id = new_session_id()`). When `PollSubagentQueue` or `HistoryRequests` succeeds on a live connection and all `needs_*` requirements of the armed incident are now met on live connections, **take** the active incident out of memory under the `DaemonPresence` lock (`flushed = inner.armed_notice.take()`), release the lock to submit `relay.lock().deliver_agent_wake("mjolnir", &format!("daemon-returned-{}", flushed.incident_id), text)` (`PlainText` with `wake: true`, stating plainly that the daemon is collecting this session's requests again and listing the deferred tools) and poke `dispatch_wake.try_send(())`, and then re-acquire the `DaemonPresence` lock: delete `daemon-return-notice.json` ONLY if `inner.armed_notice` is still `None` (if a brand-new outage started a new incident concurrently while the wake was journaling, leave the new file intact!). Separately, in `mj-controller/src/controller/subagent_park.rs` (`stop_idle_subagent_worker`), delete `{worker_root}/daemon-return-notice.json` strictly **after** `stop_worker_after_target_recovery` confirms the worker process has exited (so ownership is never shared with a live worker, and a parked child never wakes later with a stale notice when unparked; an unplanned worker crash/restart preserves the file cleanly).

Fourth, add four `#[serde(default)]` fields directly onto `QueueState` in `mj-worker/src/worker_runtime/subagents.rs:1070-1101` so every queue mutation is single-file crash-atomic inside `subagents.json`:
- `claimed_requests: BTreeSet<String>` — request IDs durably claimed by the daemon before execution.
- `answered_without_ack: BTreeSet<String>` — request IDs already answered to the MCP caller with `acknowledgment_required: false` (covers both accelerated `SendMessage` in Milestone 3 and `daemon_unavailable_outcome_unknown` below).
- `unconfirmed_send_order: BTreeMap<String, Vec<(String, String)>>` — ordered unconfirmed `(request_id, event_key)` pairs per target session (Milestone 3).
- `pending_local_review_requests: BTreeSet<String>` — active uncompleted `RequestReview` request IDs (Milestone 4).

Wire durable per-request claims:
- On the worker (`SubagentEndpoint::claim_requests(ids: &[String]) -> Result<Vec<String>>`), under the `QueueState` mutex, insert every `id` currently in `state.requests` into `state.claimed_requests`, **persist `subagents.json` before replying**, and return the claimed IDs. Wire `RelayRequest::ClaimSubagentRequests` in `mj-worker/src/worker_runtime/unix.rs` to call it.
- On the daemon (`mj-daemon/src/daemon/delegation/dispatch.rs:123-133` and `mj-daemon/src/daemon/delegation.rs` / `mj-session-runtime/src/session_manager/handle.rs`): claim at the single **`Pending -> Executing`** transition (NOT inside `execute_subagent_tool_durable`, so non-durable `ListAgents` is covered too!) whenever the target worker speaks protocol ≥ 101. If `ClaimSubagentRequests` returns without `request_id` (meaning the worker withdrew it right before the claim arrived), retire the dispatch entry cleanly as `Finished` without executing any side effect. On older workers (`protocol < 101`), skip `ClaimSubagentRequests` and execute as before.
- Inside `SubagentEndpoint::complete(result)` (under the `QueueState` mutex): remove `id` from `state.claimed_requests` and `state.pending_local_review_requests`; if `state.answered_without_ack.remove(&id)` returns `true`, immediately insert `id` into `state.caller_acknowledged` (so the reply file deletes and the receipt retires normally once the daemon acknowledges the page, preventing leaks into the 512-slot admission bound); if `result.is_error`, also remove `(id, _)` from `state.unconfirmed_send_order`.

Fifth, wire clean refusal and atomic withdrawal into `SubagentEndpoint::serve_one` and `HistoryEndpoint::query`:
In `SubagentEndpoint::serve_one` (for any action not locally handled or accelerated by Milestones 3–4):
- Before enqueueing, check `DaemonPresence::check_or_arm_queue_unavailable(tool_name)` ONLY if `request_id` is not already in `state.requests` or `state.completions`: if `is_queue_unavailable_now()` is true, do not enqueue — immediately return `SocketReply { accepted: false, acknowledgment_required: false, result: Some(daemon_unavailable_tool_result(...)), daemon: None }`. Note that the refusal message must say `"Mjolnir is not collecting this session's requests (for {n}s)..."` rather than `"unreachable"`, which stays accurate both during daemon downtime and during a > 45 s lifecycle lease.
- Otherwise enqueue durably as today, and race `await_result_registered` against both the existing 110 s worker reply budget AND a `DaemonPresence` wait that fires **ONLY when `DaemonPresence::is_queue_unavailable_now()` becomes true** (never on a fresh connected link — so requests queued behind the daemon's 32-wide lane, per-child serialization, or 300 s recovery backoff wait out the normal 110 s window unchanged!).
- When `DaemonPresence::is_queue_unavailable_now()` fires, acquire `SubagentEndpoint`'s `QueueState` mutex:
  - If `state.completions.contains_key(request_id)` → return the completed result through the normal `acknowledgment_required: true` path (never leaking a receipt!).
  - If `!state.claimed_requests.contains(request_id)` AND `!state.answered_without_ack.contains(request_id)` → atomically remove `request_id` from `state.requests`, remove `(request_id, _)` from `state.unconfirmed_send_order` and `state.pending_local_review_requests`, persist `subagents.json`, bump `generation`, arm `DaemonReturnNotice` via `DaemonPresence::arm_blocked_tool(tool_name, needs_subagent_queue: true, needs_history_queue: false)`, and return `SocketReply { accepted: false, acknowledgment_required: false, result: Some(daemon_unavailable_tool_result(...)), daemon: None }`.
  - If `state.claimed_requests.contains(request_id)` → the daemon claimed this request before stopping collection! Do NOT withdraw it. Insert `request_id` into `state.answered_without_ack` (under the same `QueueState` mutex, persisting `subagents.json` so when the daemon returns and completes it later, `complete()` sets `caller_acknowledged` and prevents a 512-slot leak!), arm `DaemonReturnNotice`, and return `SocketReply { accepted: true, acknowledgment_required: false, result: Some(daemon_unavailable_outcome_unknown_tool_result(...)), daemon: None }`.
- Because `SocketReply.result` carries the structured JSON directly with `is_error: true`, `SocketReply` and `DaemonContact` keep their exact `deny_unknown_fields` schemas unchanged. Delete the now-unreachable `not_picked_up` / `not_picked_up_advice` branch from `mj-worker-mcp/src/subagent_mcp.rs`.

In `mj-worker/src/worker_runtime/history.rs` (`HistoryEndpoint::query`):
- Before inserting, check `DaemonPresence::check_or_arm_history_unavailable(tool_name)`: if `is_history_unavailable_now()` is true, return `HistoryError::DaemonUnavailable(...)` immediately (0 ms).
- Otherwise insert and race the oneshot against `QUERY_TIMEOUT` (60 s) and `DaemonPresence::wait_until_history_unavailable()`. When presence says history collection is unavailable, drop the pending query (safe because `mj-memory` queries are pure reads), arm `DaemonReturnNotice` (`needs_history_queue: true`), and return `HistoryError::DaemonUnavailable(...)`. Update `mj-worker-mcp/src/memory_mcp/history.rs` to render `DaemonUnavailable` in the exact same structured JSON shape (`isError: true`).

Verify Milestone 2 with paused-time worker tests (`tokio::time::pause()`) and daemon dispatch tests: `WaitForChange` EOF exits cleanly on `Ok([])` and raises a protocol error on unexpected buffered bytes; a connected daemon with a slow/busy 32-wide lane never causes withdrawal at 45 s; a 30 s disconnect gap causes zero refusals; a half-open controller socket transitions to unavailable at 45 s; multi-page `Attach` replay on the history connection does not trip `mj-memory` refusal; retried `request_id`s and worker restarts preserve durable `claimed_requests` and NEVER withdraw claimed requests; claimed-then-vanished requests return `daemon_unavailable_outcome_unknown` and mark `answered_without_ack` so completion retires cleanly with zero receipt leak; `ListAgents` is claimed at `dispatch.rs:123-133`; and daemon reconnect fires one coalesced mailbox wake (while concurrent arming during flush starts a distinct incident and parking cleans up `daemon-return-notice.json` post-stop).

### Milestone 3: Always-local `send_message` accelerator between parent and own borrowed children

At the end of this milestone, `send_message` between a parent and its own live borrowed child (in either direction, exact 32-char IDs, matching `instance_id`) delivers immediately over the sibling's `control.sock` via `SubmitPeerMailbox` as an accelerator over durable `QueueState.requests`, passes only unconfirmed predecessor keys in `after_event_keys`, resubmits the same `command_id` on lost ACK before any withdrawal, decides caller-answering atomically under the `QueueState` mutex so receipts never leak, and leaves the request in `requests` so the daemon's normal handler writes `mailbox_outbox` and hits Layer-1 `command_id` dedup on the target.

Create `mj-worker/src/worker_runtime/peer_client.rs` implementing colocated sibling discovery and `SubmitPeerMailbox` framing:
- Load `self_peer: WorkerPeerInfo` from `{worker_root}/peer.json` and `self_ownership: WorkerOwnership` from `{worker_root}/ownership.json` at worker startup. If either file is missing or `self_ownership.instance_id` is `None`, disable local P2P cleanly (all sends take the normal daemon path).
- Given `SubagentToolAction::SendMessage { child_session_id: target_id, message }`:
  - Require exact 32-character ASCII hex ID (`target_id.len() == 32 && target_id.bytes().all(|b| b.is_ascii_hexdigit())`, normalized lowercase) and `target_id != self_peer.session_id`. Any prefix falls through to the daemon for global ambiguity checking.
  - Resolve `{sibling_root} = worker_root.parent().join(&target_id)`. Read `{sibling_root}/peer.json` and `{sibling_root}/ownership.json`; require matching `instance_id`.
  - Allow ONLY `own_child` (`sibling_peer.parent_session_id.as_deref() == Some(&self_peer.session_id)` and `sibling_peer.subagent_kind == Some(SubagentKind::Worker)` and `!sibling_peer.oracle`) OR `own_parent` (`self_peer.parent_session_id.as_deref() == Some(&sibling_peer.session_id)`). Reviewer children, own oracle, and unrelated sessions fall through to the daemon.
- Accelerator flow inside `SubagentEndpoint::serve_one`:
  1. First check under the `QueueState` mutex: if `state.completions.contains_key(request_id)`, return the stored completion via the normal `acknowledgment_required: true` path.
  2. Persist `SubagentToolRequest` durably into `state.requests` under the `QueueState` mutex via `enqueue_marked_at_origin` (respecting `mutating_admission_open` and closing the sender-crash double-delivery window). In the same mutex acquisition, compute `event_key` (`parent_message_event_key(&request_id)` for `own_child`, `session_message_event_key(&request_id)` for `own_parent`), inspect `state.unconfirmed_send_order.get(&target_id)`:
     - If `unconfirmed.len() >= 16`, do NOT drop the oldest entry — mark `skip_local_accelerate = true` (forcing the daemon route so ordering is never weakened) and still append `(request_id, event_key)` so subsequent sends remain ordered behind it.
     - Otherwise snapshot `after_event_keys: Vec<String>` = all currently unconfirmed `event_key`s in `unconfirmed` (skipping `event_key` itself on retry) and append `(request_id, event_key)` to `state.unconfirmed_send_order`, persisting `subagents.json`.
  3. Unless `skip_local_accelerate`, call `peer_client::submit_peer_mailbox` to `{sibling_root}/control.sock`: use a 2-second Unix connect timeout (`SOCKET_IO_DEADLINE`) and a 15-second reply read timeout (covering target journal `fsync` under load). Negotiate `RelayRequest::Hello` with `RelayProtocolRange { min: RELAY_COLOCATED_P2P_PROTOCOL, max: RELAY_PROTOCOL_VERSION }`; on connect failure or `IncompatibleProtocol` (before writing `SubmitPeerMailbox`), return `PeerSubmitOutcome::ExplicitFallback`. Otherwise verify `event.body.minimum_relay_protocol() <= negotiated` and submit `RelayRequest::SubmitPeerMailbox { command_id: mailbox_command_id(&event_key), event, after_event_keys }` stamped with `envelope.protocol_version = negotiated`.
  4. Classify the response into three explicit outcomes:
     - `PeerSubmitOutcome::Accepted { mailbox_delivery }`: under the `QueueState` mutex, **confirm** this send by removing `(request_id, _)` (and any older entries in `unconfirmed` that `after_event_keys` just proved arrived!) from `state.unconfirmed_send_order`. Next, check `state.completions.contains_key(request_id)` **under the same mutex** (single decision point for who answered the caller!): if the fast daemon ALREADY completed `request_id`, return that completion through the normal `acknowledgment_required: true` path! Otherwise insert `request_id` into `state.answered_without_ack`, persist `subagents.json` (leaving `request_id` in `state.requests` and NOT inserting into `completions`!), and immediately return `SocketReply { accepted: true, acknowledgment_required: false, result: Some(synthetic_subagent_message_result), daemon: None }` using the exact `subagent_message_result` schema (`status: "queued"`, `via: "mailbox"`, `child_session_id` for `own_child` or `session_id` + `turn_id: null` for `own_parent`, `mailbox_delivery`, and delivery-boundary `note`).
     - `PeerSubmitOutcome::ExplicitFallback` (connect failed before write, `IncompatibleProtocol`, or explicit target refusal such as `checkpoint_barrier`, `in_place_move_hold`, `Closing`/`Closed`, `checkpoint_only`, or missing predecessor in `after_event_keys`): enter Milestone 2's normal daemon-wait / withdrawal path (if `is_queue_unavailable_now()` is already true and unclaimed, withdraw immediately at 0 ms removing `(request_id, _)` from `unconfirmed_send_order`).
     - `PeerSubmitOutcome::LostAck` (read timeout or I/O error **after** writing the `SubmitPeerMailbox` frame): do NOT treat as an explicit refusal! Enter Milestone 2's wait loop, and if `is_queue_unavailable_now()` fires while `request_id` is still unclaimed, **resubmit the exact same `command_id`** once via `peer_client::submit_peer_mailbox` before withdrawing: if the retry returns `Accepted`, take the `Accepted` path above; if it returns an explicit target refusal (`Closing`, `checkpoint_barrier`, missing predecessor), withdraw cleanly; if it fails with another timeout/I/O error or connect refused after an earlier post-write failure (target outcome genuinely unknown!), mark `answered_without_ack` under the `QueueState` mutex and return `daemon_unavailable_outcome_unknown` WITHOUT withdrawing, preventing double delivery!

Verify Milestone 3 with worker-pair and daemon tests: parent ↔ own borrowed child `send_message` delivers locally with no daemon and populates `mailbox_outbox` / `list_agents` with zero duplicate turns when the daemon attaches; fast daemon beating the accelerator returns the real completion with zero leaked receipts; lost target ACK resubmits the same `command_id` instead of withdrawing; Message 2 cannot overtake a parked/barriered/unparking Message 1 because `after_event_keys` rejects until Message 1 arrives; confirmed sends are pruned from `unconfirmed_send_order` so > 512 events on a parent never stall a child; > 16 unconfirmed sends fall back to daemon instead of dropping order; and cross-instance `ownership.json`, mixed-version siblings (`protocol < 101`), and short prefixes fall through cleanly.

### Milestone 4: Daemon-published `SetReviewOpen`, always-local `handback`, and always-local `"completed"` `SubagentFinished` for plain borrowed workers

At the end of this milestone, `TurnReviewHost` publishes `RelayCommand::SetReviewOpen` to protocol-101 workers; plain borrowed workers handle `handback` locally (persisted per turn in `RelaySnapshot.recorded_handbacks` via `RecordLocalHandback`, matching `carried_command`); `record_command_completed` and autonomous turn settlement atomically return whether a turn is locally reportable under the relay mutex; eligible `"completed"` turns deliver `SubagentFinished` directly to their colocated parent's `control.sock` (passing unconfirmed predecessor keys in `after_event_keys` and recording `LocalFinishReceipt` via `RecordLocalFinish`); and the daemon suppresses duplicate `SubagentFinished` notices authoritatively when `locally_reported_finishes` matches `completed_ordinal` and the daemon's own state for that span is `"completed"`.

First, wire daemon-published `review_open` and `pending_local_review_requests`:
- On the daemon (`mj-review-host` / `mj-daemon/src/daemon/review.rs` and `mj-session-runtime/src/session_manager/standalone.rs`): whenever `TurnReviewHost` transitions a session's `has_open_work` (open, `pending_open`, verdict/override/cancel/failed-prep close, or recovery `Unknown`→`true` / settled→`false`), submit `RelayCommand::SetReviewOpen { open: child_review.holds() }` to any worker speaking protocol ≥ 101. Crucially, inside the daemon's `RequestReview` execution path (`mj-daemon/src/server_runtime/api.rs:601-648, 1687-1708`), submit and confirm `RelayCommand::SetReviewOpen { open: true }` **before** calling `CompleteSubagentRequest` for a `RequestReview` that opened a review. Also sync `SetReviewOpen` on initial session attach if `operational_state().review_open != child_review.holds()`.
- On the worker (`SubagentEndpoint`), insert `request_id` into `QueueState.pending_local_review_requests` at `RequestReview` enqueue, and remove it in `complete()` or on withdrawal (so a refused or withdrawn `RequestReview` clears cleanly and never sticks!). Effective review-open predicate is `relay.snapshot.review_open || !queue.pending_local_review_requests.is_empty()`. Note the one remaining narrow race: if a human opens a review via the UI/API at the exact millisecond a child hands back locally before `SetReviewOpen { open: true }` arrives, that local handback may already have been accepted.

Second, implement always-local `handback` for plain borrowed workers (`self_peer.subagent_kind == Some(SubagentKind::Worker)`, `!self_peer.orchestrator`, `config.handback_tool == true`, and effective `review_open == false`):
- Inside `SubagentEndpoint::serve_one` for `SubagentToolAction::Handback { message }`:
  1. Capture `originating_command_id` immediately from `relay.lock()` (the active turn's `command_id` **before** calling `check_handback`, matching `mj-daemon/src/server_runtime/api.rs:1362-1400`). If no turn is active, return the exact `"no turn is running..."` error from `mj-core`.
  2. Call `mj_core::subagent::validate_handback_message(SubagentKind::Worker, &message)`.
  3. Run the existing worker-side `check_handback` gate (`subagents.rs:1173-1247`).
  4. Re-check effective `review_open == false` (if a review opened during `check_handback`, fall through to daemon).
  5. Under the `WorkerRelay` mutex, submit `RelayCommand::RecordLocalHandback { handback: SubagentHandback { command_id: originating_command_id, message, recorded_at_ms } }` (checking `report_answers(&existing.command_id, &originating_command_id)` against `snapshot.recorded_handbacks` — returning `delivered: false` if that carried turn was already answered, or journaling `RecordLocalHandback` and returning `delivered: true` otherwise!). Complete the `Handback` request cleanly in `SubagentEndpoint::complete` so it does not execute on the daemon.
- On the daemon (`mj-daemon/src/daemon/delegation.rs` `complete_child`/`settle_child` and `mj-store/src/database/sessions.rs:756-805`): sync `RelayOperationalState.recorded_handbacks` into `subagent_handbacks` (only advancing when newer than the stored row, never letting an older entry overwrite a newer turn), AND let `settle_child` / `reconcile_children` resolve a turn's handback by checking `RelayOperationalState.recorded_handbacks` with `report_answers(&h.command_id, &outcome.command_id)` as well as SQLite so Turn 2's handback never clobbers Turn 1 before a lagging daemon judges Turn 1.

Third, make local-finish reportability an atomic decision returned from the `WorkerRelay` completion transition (fixing v2 item B!):
- Track the active turn's projection span (`turn_start_position`: `CommandStarted` ordinal on normal prompt, steer event ordinal on `Steer`, `turn.start_ordinal` with `command_id = harness_turn_id(start_ordinal)` on autonomous `HarnessTurnSettled`) and the turn's last non-empty assistant message segment text (capped only at `RELAY_MAILBOX_BYTE_BUDGET` so `bounded_report` calculates exact omitted character counts) inside `WorkerRelay`, matching `mj-transcript/src/projection/observation.rs:32-62, 381-491, 929-1000` and `mj-store/src/database/materialized.rs:17-125, 462-542`.
- Change `record_command_completed` (for `RelayCommandOutcome::Prompt`) and the autonomous settle handler (`HarnessTurnSettled`) in `mj-worker/src/relay/commands.rs` to compute and return `Option<ReportableLocalFinish>` **inside the `WorkerRelay` mutex, immediately after promotion runs**, checking:
  - Nothing was promoted into a next turn (`execution == RelayExecutionState::Idle`, `queued_prompts.is_empty()`, no active turn, no active `mailbox_hook_lease`, no pending waking `pending_mailbox_events`, no close barrier / closing state).
  - Clean `"completed"` outcome (`stop_reason` is normal end-of-turn, `diagnostic.is_none()`, not cancelled/interrupted, no provider/capacity/auth retry or continuation armed).
  - `!self.snapshot.review_open` (the dispatcher also checks `queue.pending_local_review_requests.is_empty()`).
  - Handback / unanswered-wake rules: if `handback_tool == true`, a `SubagentHandback` matching `report_answers(&h.command_id, &turn_command_id)` MUST be present in `self.snapshot.recorded_handbacks` (otherwise return `None`, deferring to the daemon for `HandbackReminder` + `HoldFollowUp`). If `carries_mailbox_wake(&turn_command_id)` and neither a matching handback nor non-empty assistant output exists, return `None` (deferring to the daemon for `mailbox_unanswered`).
  - Linearization rule: any work arriving after the mutex releases starts a brand-new turn with its own finish report.
- In `mj-worker/src/worker_runtime/unix/dispatch.rs`, when `record_command_completed` or autonomous settle returns `Some(reportable)` and `self_peer` is a plain borrowed worker (`subagent_kind == Some(SubagentKind::Worker)`, `!orchestrator`, `parent_session_id == Some(parent_id)`) and `pending_local_review_requests.is_empty()`:
  - Build `identity = SubagentFinishIdentity::Turn { start_position, completed_ordinal, state: "completed".into() }`, `event_key = subagent_report_key(&parent_id, &self_peer.session_id, &identity)`, `command_id = mailbox_command_id(&event_key)`, and `report = build_completed_worker_report(...)` (`report_source = "handback"` or `"last_message"`, `task_name = self_peer.task_name`, `report_dir = self_peer.report_dir`, `facts = work_facts`).
  - Read any unconfirmed predecessor keys for `parent_id` from `QueueState.unconfirmed_send_order` (`after_event_keys`, so `SubagentFinished` cannot overtake the child's own earlier `send_message` to its parent!).
  - Spawn a bounded async task calling `peer_client::try_deliver_subagent_finished` to `{root.parent()}/{parent_id}/control.sock` via `SubmitPeerMailbox` (verifying `ownership.json` `instance_id` match and `event.body.minimum_relay_protocol() <= negotiated`).
  - On `PeerMailboxAccepted`, record `LocalFinishReceipt { completed_ordinal, command_id: turn_command_id, event_key, identity }` durably in the child's `RelaySnapshot` via `RelayCommand::RecordLocalFinish` (under the relay mutex). On refusal or unreachable parent, do nothing — the daemon will deliver `SubagentFinished` on reconciliation.
- On the daemon (`mj-daemon/src/server_runtime/api.rs` `reconcile_children` and `mj-daemon/src/daemon/delegation.rs` `settle_child`): before enqueueing `SubagentFinished` for a child's `finished_span` (`completed_ordinal`), check the child's `RelayOperationalState.locally_reported_finishes` for a receipt matching `completed_ordinal`. Suppress the daemon's `SubagentFinished` enqueue **ONLY when the receipt matches `completed_ordinal` AND the daemon's own computed `child.state` for that span is `"completed"`** — in that case persist `subagent_sessions.reported_finish = identity` directly in SQLite and return `ChildDisposition::Reported` so `settle_child` proceeds straight to auto-park (`ReserveIdle`). If the daemon computed a different state (for example `"failed"`), enqueue the daemon's notice normally so the parent receives the correction.

Verify Milestone 4 with targeted worker and daemon tests: a **span & last-message parity test** running recorded journals (normal, steered, autonomous, restart continuation) through both `WorkerRelay` and `mj-transcript` + `mj-store` materialized projection verifying identical `SubagentFinishIdentity` and report text; Turn A finishing while a queued parent message immediately promotes Turn B inside `record_command_completed` returns `None` (no premature Turn A report); `SubagentFinished` passes unconfirmed child→parent `after_event_keys` so it never overtakes an earlier child `send_message`; `carried_command` matches restart-continuation handbacks and per-turn `recorded_handbacks` prevents Turn 2 from clobbering Turn 1; `SetReviewOpen` + `pending_local_review_requests` block local handback/finish across open/human/concurrent reviews and clear cleanly on refused/cancelled reviews; and daemon suppression requires `child.state == "completed"`.

### Milestone 5: Paused-time timing tests, real-time isolated-instance integration test, and full workspace verification

At the end of this milestone, fast paused-time worker tests cover every 30 s / 45 s timing scenario without slowing CI, one real-time isolated-instance integration test proves the complete machine-upgrade workflow end to end, and all affected workspace tests, clippy, and formatting pass.

Cover all four long-timer scenarios in worker-level tests using `tokio::time::pause()` and `tokio::time::advance(...)`:
1. 30-second simulated routine upgrade (store-open delay) producing zero `daemon_unavailable` refusals and zero spurious return wakes.
2. 45-second half-open controller connection transitioning to unavailable, withdrawing unclaimed requests, and firing one coalesced return wake on reconnect.
3. Unclaimed request sitting > 60 s behind a connected healthy daemon's busy lane NEVER getting withdrawn.
4. Claimed-then-vanished request returning `daemon_unavailable_outcome_unknown` and retiring cleanly without receipt leaks once the daemon returns and completes it.

Add one fast real-time isolated-instance integration test in `mj-daemon` / `mj-controller` (with an internal test-only grace override or focused run) using scripted fake ACP harnesses covering:
1. Clean daemon stop and `SIGKILL` during active parent + borrowed child work: Turn 1 local `handback` + `SubagentFinished` → parent local `send_message` → Turn 2 local `SubagentFinished` → daemon-only calls (`spawn_worker`, `list_agents`, `request_review`, `search_history`) failing cleanly with `daemon_unavailable` and zero ghost executions → daemon restart delivering one coalesced mailbox wake, zero duplicate `SubagentFinished` notices, full `list_agents` visibility via `mailbox_outbox` catch-up, and retried `list_agents` / `spawn_worker` succeeding.
2. Daemon `SIGKILL` during an in-flight claimed `spawn_worker` returning `daemon_unavailable_outcome_unknown` and recovering idempotently on restart.
3. Cross-route message ordering (parked child M1 via daemon → unpark → M2 via `SubmitPeerMailbox` blocked by `after_event_keys` until M1 arrives).
4. Mixed-version siblings (`protocol < 101`) and cross-instance `ownership.json` isolation falling through cleanly.

## Concrete Steps

All commands run from the repository root (`/home/jonathan/Projects/mjolnir/.mj/clones/890dd26dec84a529c4eca598bc53d0c1`, or the implementing checkout's root).

After Milestone 1, run:

    cargo test -p brokk-mj-core -p brokk-mj-store -p brokk-mj-worker-launch -p brokk-mj-worker-staging
    cargo test -p brokk-mj-worker-runtime -- submit_peer_mailbox

Expect all existing tests plus the new `SubmitPeerMailbox` admission and snapshot migration tests to pass with 0 failures.

After Milestone 2, run:

    cargo test -p brokk-mj-worker-runtime -p brokk-mj-worker-mcp -p brokk-mj-daemon -- daemon_presence claim withdraw wait_for_change

Expect all new `WaitForChange` EOF, paused-time 30 s/45 s grace, half-open socket, busy-lane non-withdrawal, durable claim/restart, `answered_without_ack` retirement, `daemon_unavailable_outcome_unknown`, and coalesced return-notice tests to pass.

After Milestone 3, run:

    cargo test -p brokk-mj-worker-runtime -p brokk-mj-daemon -- peer_client send_message_accelerator

Expect all colocated `send_message` accelerator, lost-ACK resubmit, unconfirmed `after_event_keys` ordering, > 512 event non-stalling, fast-daemon race, cross-instance isolation, mixed-version fallback, and daemon `mailbox_outbox` catch-up tests to pass.

After Milestone 4, run:

    cargo test -p brokk-mj-worker-runtime -p brokk-mj-review-host -p brokk-mj-daemon -p brokk-mj-controller -- handback subagent_finished set_review_open parity

Expect all span/last-message parity, atomic `record_command_completed` reportability, `SetReviewOpen`, `carried_command` per-turn handback, `locally_reported_finishes` `"completed"`-gated suppression, and unanswered-wake deferral tests to pass.

After Milestone 5, run the affected workspace suites and formatting/lint gates:

    cargo test -p brokk-mj-core -p brokk-mj-store -p brokk-mj-worker-launch -p brokk-mj-worker-staging -p brokk-mj-worker-mcp -p brokk-mj-worker-runtime -p brokk-mj-session-runtime -p brokk-mj-review-host -p brokk-mj-controller -p brokk-mj-daemon
    cargo clippy --workspace --all-targets -- -D warnings
    cargo fmt --all -- --check

Expect 0 test failures, 0 clippy warnings, and clean formatting.

## Validation and Acceptance

Acceptance is defined by observable end-to-end behavior:

1. **Always-local `send_message` accelerator with strict ordering, lost-ACK safety, and full daemon visibility:** Between a parent and its own live borrowed child (exact 32-char ID, matching `ownership.json` `instance_id`), `send_message` delivers via `SubmitPeerMailbox` in milliseconds whether the daemon is up or down, refuses to overtake any earlier unconfirmed daemon-routed message via `after_event_keys`, resubmits the same `command_id` on lost ACK before ever withdrawing, never leaks 512-slot receipts regardless of daemon completion timing, and stays in `requests` so the daemon's normal handler writes `mailbox_outbox`, deduplicates via Layer-1 `command_id` on the target, and displays the delivery in `list_agents`.
2. **Always-local `handback` and `"completed"` `SubagentFinished` for plain borrowed workers:** With the daemon up or stopped, a plain borrowed child handles `handback` locally (capturing `originating_command_id` before `check_handback`, matching `carried_command` across continuations, keeping per-turn handbacks in `RelaySnapshot.recorded_handbacks`), finishes normal/steered/autonomous turns, never emits Turn A if Turn B was promoted inside `record_command_completed`, passes unconfirmed child→parent `after_event_keys`, and delivers `SubagentFinished` directly to its live `Idle` or `Running` parent with `work_facts` and exact `bounded_report` output. On daemon catch-up, `locally_reported_finishes` suppresses duplicate notices when the daemon's computed state is `"completed"`, `recorded_handbacks` prevents bogus reminders, `SetReviewOpen` + `pending_local_review_requests` block premature settling across open/human/concurrent reviews and clear on refusal/cancellation, and empty unanswered mailbox wakes defer for `mailbox_unanswered`.
3. **Transparent upgrades + fast clean `daemon_unavailable` with durable claims:** Routine daemon upgrades lasting ~30 s and requests waiting behind a connected daemon's busy 32-wide lane complete with zero spurious refusals. During a real outage or half-open SSH proxy, the first daemon-only call (`spawn_worker`, `list_agents`, `close`, `fetch`, `mj-review`, `mj-memory`, or non-local/parked `send_message`) waits 45 s, atomically withdraws if unclaimed, and returns `status: "daemon_unavailable"`, `accepted: false`, `will_notify_on_return: true`, `isError: true`; subsequent calls fail immediately (0 ms). Unclaimed requests produce zero ghost executions on daemon return. A request claimed at `dispatch.rs` before the daemon vanished stays durable, records `answered_without_ack`, and returns `status: "daemon_unavailable_outcome_unknown"`, `accepted: true`, `claimed: true`, `will_notify_on_return: true`, `isError: true`.
4. **Coalesced daemon-return wake:** A session that received one or more `daemon_unavailable` or `daemon_unavailable_outcome_unknown` replies receives exactly one mailbox wake naming the deferred tools once the daemon reconnects and resumes draining the required queues (`PollSubagentQueue` and/or `HistoryRequests`). Idle sessions and parked children do not receive stale wakes.
5. **Backward compatibility:** Protocol-101 daemons continue talking cleanly to pre-101 workers (skipping `ClaimSubagentRequests` and `SetReviewOpen`), mixed-version siblings fall through safely, `SocketReply`, `DaemonContact`, and `WorkerLaunchConfig` `deny_unknown_fields` contracts remain intact, `quiet_at` and in-place Move / checkpoint-only workers are unaffected, and existing `stop`/`liveness`/`holder` and mailbox protocol compatibility tests pass without regression.

## Idempotence and Recovery

Every worker-side and daemon-side step is single-file crash-atomic and idempotent. `SubmitPeerMailbox` uses deterministic `command_id = mailbox_command_id(&event_key)` (`"mailbox-" + sha256(event_key)`), so concurrent or retried submits from P2P and the daemon hit Layer-1 `handled_commands` deduplication on the target and return the exact original `accepted_ordinal` (within the 512-entry `RELAY_RETRY_ID_RETENTION` window; Layer-2 key-only dedup returns `latest_ordinal`). `SendMessage` requests remain durably in `QueueState.requests` before direct submission, closing sender-crash double-delivery windows and ensuring the daemon backfills `mailbox_outbox` idempotently. Durable claims, `answered_without_ack`, unconfirmed send order, and `pending_local_review_requests` live directly in `QueueState` (`subagents.json`), while `review_open`, `recorded_handbacks`, and `locally_reported_finishes` live in `RelaySnapshot` via journaled relay-local commands—eliminating non-atomic cross-file state splits. `daemon-return-notice.json` is armed inside the `DaemonPresence` lock, taken out per incident at flush, deleted strictly after `deliver_agent_wake` commits (leaving any newly armed incident intact), and cleaned up by `stop_idle_subagent_worker` strictly after the parked worker exits.

## Artifacts and Notes

Expected `daemon_unavailable` MCP payload for an unclaimed refusal (`isError: true`):

    {
      "status": "daemon_unavailable",
      "accepted": false,
      "tool": "spawn_worker",
      "daemon_disconnected_seconds": 45,
      "will_notify_on_return": true,
      "error": "Mjolnir is not collecting this session's requests (for 45s), so spawn_worker was not queued or executed. Continue with local work or wait; Mjolnir will notify you via mailbox as soon as the daemon resumes collecting requests so you can retry."
    }

Expected `daemon_unavailable_outcome_unknown` MCP payload when the daemon vanished after claiming the request (`isError: true`):

    {
      "status": "daemon_unavailable_outcome_unknown",
      "accepted": true,
      "claimed": true,
      "request_id": "8e5354e90a65531cfbbcb5eb739e3b82",
      "tool": "spawn_worker",
      "daemon_disconnected_seconds": 45,
      "will_notify_on_return": true,
      "error": "The Mjolnir daemon claimed this spawn_worker request before stopping collection, so its outcome is unknown. Do not retry a mutating call; wait for the daemon-return mailbox notification and then inspect state with list_agents."
    }

Expected immutable `{worker_root}/peer.json` written alongside `launch.json` and `ownership.json`:

    {
      "session_id": "8e5354e90a65531cfbbcb5eb739e3b82",
      "parent_session_id": "890dd26dec84a529c4eca598bc53d0c1",
      "subagent_kind": "worker",
      "orchestrator": false,
      "oracle": false,
      "task_name": "map-steady-state-ops",
      "report_dir": "/path/to/repo/.mj/agents/8e5354e90a65531cfbbcb5eb739e3b82"
    }

## Interfaces and Dependencies

In `mj-core/src/mailbox.rs` (re-exporting `mailbox_command_id` in `mj-store/src/mailbox_outbox.rs`):

    pub fn mailbox_command_id(event_key: &str) -> String;
    pub fn parent_message_event_key(request_id: &str) -> String;
    pub fn session_message_event_key(request_id: &str) -> String;

In `mj-core/src/subagent.rs` (re-exporting `subagent_report_key` in `mj-store/src/database/delegation.rs`):

    pub fn subagent_report_key(
        parent_session_id: &str,
        child_session_id: &str,
        identity: &SubagentFinishIdentity,
    ) -> String;

    pub fn validate_handback_message(kind: SubagentKind, message: &str) -> anyhow::Result<()>;

    #[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
    pub struct LocalFinishReceipt {
        pub completed_ordinal: u64,
        pub command_id: String,
        pub event_key: String,
        pub identity: SubagentFinishIdentity,
    }

    pub struct CompletedWorkerReportInput<'a> {
        pub child_session_id: &'a str,
        pub task_name: &'a str,
        pub report_dir: Option<&'a str>,
        pub output: Option<&'a str>,
        pub report_source: &'a str,
        pub facts: crate::work_facts::WorkFacts,
    }

    pub fn build_completed_worker_report(
        input: CompletedWorkerReportInput<'_>,
    ) -> crate::mailbox::SubagentFinishedReport;

In `mj-core/src/relay.rs`, `mj-core/src/relay/protocol.rs`, and `mj-core/src/relay/snapshot.rs`:

    pub const RELAY_COLOCATED_P2P_PROTOCOL: u32 = 101;
    pub const RELAY_PROTOCOL_VERSION: u32 = RELAY_COLOCATED_P2P_PROTOCOL;

    // RelayRequest additions:
    SubmitPeerMailbox {
        command_id: String,
        event: crate::mailbox::MailboxEvent,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        after_event_keys: Vec<String>,
    },
    ClaimSubagentRequests {
        request_ids: Vec<String>,
    },

    // RelayResponsePayload additions:
    PeerMailboxAccepted {
        command_id: String,
        ordinal: u64,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        mailbox_delivery: Option<crate::mailbox::MailboxDeliveryMode>,
    },
    SubagentRequestsClaimed {
        claimed: Vec<String>,
    },

    // RelayCommand additions (relay-local):
    SetReviewOpen { open: bool },
    RecordLocalHandback { handback: crate::subagent::SubagentHandback },
    RecordLocalFinish { receipt: crate::subagent::LocalFinishReceipt },

    // RelaySnapshot & RelayOperationalState defaulted additions (with snapshot schema bump):
    #[serde(default)]
    pub review_open: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recorded_handbacks: Vec<crate::subagent::SubagentHandback>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub locally_reported_finishes: Vec<crate::subagent::LocalFinishReceipt>,

In `mj-core/src/worker_launch.rs`:

    pub const WORKER_PEER_FILE: &str = "peer.json";

    #[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
    pub struct WorkerPeerInfo {
        pub session_id: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pub parent_session_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pub subagent_kind: Option<crate::subagent::SubagentKind>,
        #[serde(default)]
        pub orchestrator: bool,
        #[serde(default)]
        pub oracle: bool,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pub task_name: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pub report_dir: Option<String>,
    }

In `mj-worker/src/worker_runtime/daemon_presence.rs` and `mj-worker/src/worker_runtime/peer_client.rs`:

    pub const DAEMON_UNAVAILABLE_GRACE: std::time::Duration = std::time::Duration::from_secs(45);
    pub const DAEMON_RETURN_NOTICE_FILE: &str = "daemon-return-notice.json";

    pub enum PeerSubmitOutcome {
        Accepted {
            mailbox_delivery: Option<mj_core::mailbox::MailboxDeliveryMode>,
        },
        ExplicitFallback,
        LostAck,
    }

---

## Revision Notes

- **2026-11-30 (v2):** Revised following first peer review by session "MJ Advisor" (14 findings) and user trade-off decisions (always-local `SubagentFinished`, parent ↔ own borrowed children only with exact 32-char IDs and `instance_id`, 45 s grace). Added `SubmitPeerMailbox` (protocol 101), durable `ClaimSubagentRequests`, `send_message` accelerator preserving daemon `mailbox_outbox` ownership, `after_event_keys` ordering, daemon-published `SetReviewOpen`, per-turn `carried_command` handbacks, `locally_reported_finishes`, and strict `WaitForChange` EOF handling.
- **2026-11-30 (v3):** Revised following second-pass review by "MJ Advisor" (items A–P; reviewer confirmed no third pass needed once A–F are fixed):
  - **A:** Removed the "connected with no claim" 45 s withdrawal branch so requests queued behind a healthy daemon's 32-wide lane, per-child serialization, or 300 s recovery backoff are never withdrawn; documented long lifecycle leases and updated refusal text to "not collecting this session's requests".
  - **B:** Moved local-finish reportability inside the `WorkerRelay` mutex at `record_command_completed` / autonomous settle (returned atomically after promotion) so Turn A is never reported after Turn B already started; dropped nonexistent `snapshot.expected_continuation`.
  - **C:** Dropped the `quiet_at` / `ActivityFacts` change so in-place Move (`safe_to_move`) and checkpoint-only workers are unaffected.
  - **D:** Distinguished `PeerSubmitOutcome::LostAck` from `ExplicitFallback` (15 s target reply read timeout, and idempotent resubmit of the same `command_id` before any withdrawal).
  - **E:** Consolidated caller-answering into one decision under the `QueueState` mutex using `answered_without_ack` for both accelerated sends and `daemon_unavailable_outcome_unknown` (returning an already-present completion via the normal ack path) and documented the 512-slot outage capacity.
  - **F:** Dropped non-atomic `p2p-queue-state.json` and nonexistent `worker-p2p-relay.json`, storing queue P2P fields directly on `QueueState` in `subagents.json` (with `#[serde(default)]`) and relay P2P fields directly in `RelaySnapshot` via journaled relay-local commands (`SetReviewOpen`, `RecordLocalHandback`, `RecordLocalFinish`) and a snapshot schema bump.
  - **G–P:** Pruned confirmed sends from `unconfirmed_send_order` (falling back to daemon past 16 entries and passing unconfirmed keys on `SubagentFinished`), replaced undefined review sequence markers with `pending_local_review_requests` cleared on completion/withdrawal (daemon applies `SetReviewOpen { open: true }` before completing `RequestReview`), gated duplicate finish suppression on `child.state == "completed"`, placed `ClaimSubagentRequests` at `dispatch.rs:123-133` so `ListAgents` is covered, dropped dead `daemon_protocol` from `peer.json`, refreshed history presence on any request on the history connection during multi-page replay, used incident-taking notice flush + post-stop park cleanup, added a span/last-message parity test, documented the half-open `ReserveIdle` barrier limitation, and moved 30 s/45 s timing tests to paused tokio time.
