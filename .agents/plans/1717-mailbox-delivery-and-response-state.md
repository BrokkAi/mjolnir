# Separate mailbox delivery and response state from transport acceptance (#1717)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. This document must be maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

Today Mjolnir conflates two distinct facts under the word "delivered": the daemon outbox submitting a mailbox event into the worker's relay journal (transport acceptance), and the worker actually waking or delivering to the harness and observing a response. `InputProgress` maps an accepted outbox row straight to `status: "delivered"` (`mj-daemon/src/server_runtime/api/subagent_input.rs:1098-1102`) before the model has ever seen it. Meanwhile, `list_agents` and parent finish notices rely on a `#1705` heuristic scan (`mj-store/src/database/materialized.rs:17-135`) over `session_turn_usage` plus the single latest row of `subagent_handbacks`, which fails on four known edge cases: a later handback overwrites the only stored handback row so an earlier answered wake appears unanswered; checkpoint restore loses the wake's event-key attribution unless retained in the store; a worker restart mid-wake can select the interrupted wake attempt as the report turn instead of the earlier substantive output; and repeated finishes re-emit resend advice for already-reported message keys.

After this change, the protocol-100 relay journal remains the single fact authority without any wire protocol bump or archive format change: `CommandQueued` already records mailbox acceptance and `MailboxWake` event claims, `MailboxEventsDelivered` already records prompt attachment and tool-hook/steering explicit acknowledgements, `CommandCompleted` / `CommandInterrupted` already record turn outcomes (including `prompt_unanswered`), `carried_command` already links restart continuations to their root command, and checkpoint restore already preserves the wake's exact `command_id`. The daemon projects each key's acceptance, carrier command, and delivery path into one SQLite sidecar (`mailbox_delivery_state`) inside `ProjectionPage::apply`'s existing transaction, records per-turn handbacks directly inside `record_subagent_handback_to`'s existing transaction (one writer, zero worker round-trip, fixing duplicate detection and protecting newer latest handbacks), computes semantic wake/prompt delivery status at read time from `session_turn_usage` plus per-turn (or pre-upgrade latest) handback while preserving explicit hook/steering acknowledgements, fixes report-turn selection over `session_turn_usage` to identify wake turns via `carries_mailbox_wake(command_id)`, consult per-turn or pre-168 latest handbacks, and skip interrupted wake attempts, and deduplicates unanswered-key resend advice atomically in `enqueue_subagent_reports` using `#1459`'s durable finish-report pattern. `InputProgress`, `list_agents`, finish notices, and `send_message` MCP receipts all read this single view, historical or uncovered records explicitly expose `unknown`, and `#1705`'s latest-handback heuristic and `accepted => delivered` mapping are deleted.


## Progress

- [x] (2026-11-30 13:55Z) Completed initial architecture reconnaissance covering relay protocol, handback, checkpoint restore, store compatibility, HTTP `/api/v1`, and `#1705` deletions.
- [x] (2026-11-30 14:15Z) Incorporated MJ Advisor's review (`.mj/agents/ea086d159ba4788f1f6c27c200f73e32/review-notes.md`) and verified protocol-100 observations, `MaterializedSessionMutation`, checkpoint restore ID preservation, hook/steering acks, and handback attribution against `HEAD` (`91a4916b9`).
- [x] (2026-11-30 14:30Z) Incorporated MJ Advisor's six v2 sign-off edits (`carries_mailbox_wake`, pre-168 latest-handback fallback, fixed duplicate check in `record_subagent_handback_to`, dropped `coverage_epoch` and unused `summary`, stated protocol >= 13 assumption explicitly, added web/browser validation for shared `SubagentFinishedReport`).
- [x] (2026-11-30 19:51Z, reverified) Milestone 1: Extended daemon-internal `MaterializedSessionMutation` and `mj-transcript` projection to extract mailbox acceptance, wake/prompt claim-to-carrier links, and hook/steering acknowledgements from existing protocol-100 observations.
- [x] (2026-11-30 19:51Z, reverified) Milestone 2: Breaking SQLite migration (revision 168) adding `mailbox_delivery_state` and `subagent_turn_handbacks`, transactional projection, fixed `record_subagent_handback_to` duplicate/overwrite guards, unified read-time status derivation, and fixed `session_turn_usage` report query.
- [x] (2026-11-30 19:51Z, reverified) Milestone 3: Cut over `InputProgress`, `list_agents`, finish notifications (with `#1459`-style transactional unanswered-key dedup in `enqueue_subagent_reports`), and `send_message` MCP receipts; delete `#1705` latest-handback heuristics and `accepted => delivered` mapping.
- [x] (2026-11-30 19:51Z) Milestone 4: Audited the acceptance matrix, ran the real-worker fake-ACP scenario and web suites, and validated the affected workspace crates.
- [x] (2026-11-30 20:10Z) Round-1 review: Record `/clear` discards for accepted pending mail, recover sender attribution for delivered pre-upgrade mail, and limit resend advice to parent-origin messages; validated all three regressions and affected suites.
- [x] (2026-11-30 20:21Z) Round-2 review: Report cleared accepted receipts as discarded and carry outbox timestamps through the projected delivery view; validated receipt and chronological-order regressions, store and daemon API suites, and clippy.


## Surprises & Discoveries

- Observation: The outbox receipt and projected delivery must both consult the sidecar discard, and the full outbox already supplies timestamps for older and peer messages omitted from the 64-row parent-message cache.
  Evidence: `clear_mailbox_commits_with_projection_and_replay_preserves_newer_events` and `older_parent_and_peer_deliveries_keep_outbox_timestamps_and_order`.

- Observation: `/clear` can discard a relay-accepted event before it is claimed; the projection must record that terminal discard alongside the outbox reset frontier and clear it only on a subsequent claim or explicit acknowledgement.
  Evidence: `mailbox_delivery_state_clear_discards_only_pending_and_allows_new_claims`.

- Observation: Deliveries after upgrade may be the first projected observation carrying sender metadata; matching retained outbox rows also supply missing attribution, while only parent-origin unanswered messages warrant parent resend advice.
  Evidence: `mailbox_delivery_state_recovers_pre_upgrade_outbox_attribution` and `unanswered_wake_notice_retains_the_report_and_names_the_messages`.

- Observation: An output-bearing wake can be followed by the existing handback reminder, so the final substantive report may come from that reminder rather than the wake's raw output.
  Evidence: The real-worker fake-ACP scenario checks the wake's `acknowledged` state and the resulting report while leaving reminder policy intact.

- Observation: After a daemon restart a parked child has no published worker protocol. Choosing the legacy prompt route at that point bypasses mailbox attribution for a resend; after the worker resumes, its published protocol can make the routing decision.
  Evidence: `tests/e2e/delegation.py --unanswered-wake-only` reproduced a direct-turn resend before the routing fix and passed after it.

- Observation: An empty restart continuation cannot prove that the interrupted wake was unseen. Its delivery must remain `unknown`; the continuation's empty outcome alone is insufficient to declare it `unanswered`.
  Evidence: `mailbox_delivery_state_interrupted_wake_with_empty_restart_is_unknown`.

- Observation: A seeded or restored materialized projection can contain its latest turn without a corresponding `session_turn_usage` row. The store includes that current latest turn in its selection before retained historical usage, so ordinary failures remain visible while an unanswered wake is still skipped.
  Evidence: `projected_turns` and `child_report_view_uses_seeded_latest_turn_without_usage_history`.

- Observation: A loaded report selection with no substantive turn differs from a report that has not yet been loaded. Keeping those states distinct prevents an all-unanswered wake history from being classified as a child failure or borrowing unrelated transcript text.
  Evidence: `ChildReportSelection` and `no_substantive_report_does_not_reuse_the_wakes_output`.

- Observation: A `failed` projected delivery can mean its carrier turn failed after receiving the message. Such a delivery remains visible as failed, but must not trigger #1459's transport notice claiming that it was not delivered.
  Evidence: `InputProgress::failed_deliveries` distinguishes carrier paths from transport failures.

- Observation: Repeated reports must filter previously advised unanswered deliveries from their rendered delivery lines as well as from `unanswered_event_keys`; otherwise the next notice still names older keys even though it does not repeat resend advice.
  Evidence: The transactional outbox dedup regression covers A+B followed by C.

- Observation: Child readiness and finish identity use the latest worker turn, while the report and failure classification can belong to an earlier substantive turn. Both are retained separately so an empty or interrupted mailbox wake does not change reminder or hold decisions.
  Evidence: `child_snapshots`, `finish_identity`, and `load_child_report_view`.

- Observation: A mailbox receipt uses the durable outbox key derived from the original request, while the HTTP `SessionMessageResponse` remains strict and unchanged. The MCP result adds that key after routing and reads the transport receipt without claiming delivery.
  Evidence: `subagent_message_result` and `mailbox_delivery_state`.

- Observation: A pre-168 handback must be copied to `subagent_turn_handbacks` when a newer handback first replaces the legacy latest row; otherwise an older answered wake loses its sole historical answer after the upgrade. The copy is performed in the same transaction as the new handback.
  Evidence: `record_subagent_handback_to` and revision-168 read fallback.

- Observation: Worker turns are serial, but the handback can precede projection of its active turn. Against a completed older turn, a not-yet-projected current turn ranks newer; a late completed handback cannot replace an unprojected current handback.
  Evidence: Parent review of `session_turn_usage` projection ordering and worker turn serialization.

- Observation: Every semantic fact required from the relay journal is already present in protocol 100: `CommandQueued` contains full `RelayCommand::DeliverMailboxEvent { event }` (`mj-core/src/relay/snapshot.rs:103-112, 1442-1448`, currently skipped at `mj-transcript/src/projection/observation.rs:309-312`) and `RelayCommand::MailboxWake { events }` with its `command_id` and complete events (`observation.rs:241-255`); `MailboxEventsDelivered` contains `event_keys`, `path`, optional `prompt_command_id`, `lease_id`, and `steering` (`snapshot.rs:1539-1557`, currently ignored for key/path projection at `observation.rs:1014-1030`); `CommandCompleted` carries `prompt_unanswered` (since protocol 13 / `#970`) and failure reasons (`observation.rs:442-490`); `CommandInterrupted` is already projected (`observation.rs:545-555`); and `mj_core::continuation::carried_command` and `carries_mailbox_wake` (`mj-core/src/continuation.rs:19-50, 80-85`) already decode restart continuations and identify mailbox wakes by command ID.
  Evidence: Direct code audit of `mj-core/src/relay/snapshot.rs`, `mj-core/src/storage.rs:200-225`, `mj-transcript/src/projection/observation.rs`, and `mj-core/src/continuation.rs`.

- Observation: Tool-hook `MailboxEventsDelivered` carries `prompt_command_id: None` (and envelope command ID `None` unless the lease also carries steering, `mj-worker/src/relay/commands.rs:3537-3566`). Issue `#1717` explicitly specifies `"Tool-hook and steering paths keep their existing explicit acknowledgements"`, whereas counted-output settlement governs `MailboxWake` and prompt-attached turns.
  Evidence: Verified in `mj-worker/src/relay/commands.rs:3537-3566` and `mj-core/src/relay/snapshot.rs:1335-1341, 1539-1557` (confirmed with MJ Advisor).

- Observation: Pre-revision-168 sessions have neither `mailbox_delivery_state` rows nor `subagent_turn_handbacks` rows; their prior wakes exist only in `session_turn_usage` (identifiable via `carries_mailbox_wake(command_id)`), and their prior handbacks exist only in `subagent_handbacks` (latest row). Checking `carries_mailbox_wake(command_id)` instead of sidecar presence for wake-turn classification and accepting either `subagent_turn_handbacks` or the pre-168 `subagent_handbacks` row for that command avoids regressing already-answered pre-upgrade turns.
  Evidence: MJ Advisor v2 review (`mj-core/src/continuation.rs:80-85`, `mj-store/src/database/sessions.rs:767-805`).

- Observation: `record_subagent_handback_to` (`mj-store/src/database/sessions.rs:782-805`) currently checks "already reported" only against the single latest `subagent_handbacks` row and overwrites it unconditionally. Checking `subagent_turn_handbacks` for duplicates and guarding `subagent_handbacks` so a late handback for an older root command cannot overwrite a newer latest handback closes both gaps in one transaction.
  Evidence: Direct inspection of `mj-store/src/database/sessions.rs:767-805`.

- Observation: `SubagentFinishedReport` (`mj-core/src/mailbox.rs:186-218`) does not carry `#[serde(deny_unknown_fields)]`, so adding an optional `#[serde(default, skip_serializing_if = "Vec::is_empty")] unanswered_event_keys: Vec<String>` field is wire-safe for older workers and clients; because it is a shared wire type consumed by the web UI, web unit and deterministic browser tests must be included in validation.
  Evidence: Direct inspection of `mj-core/src/mailbox.rs:186-218` and MJ Advisor v2 review.


## Decision Log

- Decision: When a child has no published protocol, wait for its resumed worker and recheck the same mailbox compatibility rule before committing a direct prompt; an actually older worker still takes the legacy route.
  Rationale: Keeps durable mailbox keys for modern parked workers without guessing that an unknown worker supports the protocol.
  Date/Author: 2026-11-30 / Milestone 4 implementation

- Decision: Treat an empty restart continuation following an interrupted or cancelled attempt as `unknown` rather than `unanswered`.
  Rationale: The continuation cannot establish whether the interrupted attempt acted on the original delivery.
  Date/Author: 2026-11-30 / Milestone 4 acceptance requirement

- Decision: Do **not** bump relay protocol to 101, add `MailboxDeliverySettled` or `SubagentHandbackRecorded` wire observations, or bump the checkpoint archive format (`CanonicalQueuedPrompt`, which has `deny_unknown_fields` at `mj-core/src/archive.rs:760-770`). Project existing protocol-100 observations via daemon-internal `MaterializedSessionMutation` into `mailbox_delivery_state` and compute wake/prompt outcomes at read time from `session_turn_usage` + handbacks.
  Rationale: Eliminates update-ordering races, late-handback races, snapshot bloat, archive breakage, and worker round-trip failure modes. Cross-store archive imports without sidecar rows transparently report `unknown`.
  Date/Author: 2026-11-30 / Parent (after MJ Advisor review)

- Decision: Assume no worker older than relay protocol 13 (pre-`#970`, September 2026, before `prompt_unanswered` existed) attaches to a revision-168 store, and add no per-event protocol-version plumbing to `ProjectionPage::apply`.
  Rationale: `ProjectionPage::apply` receives `MaterializedSessionMutation`, not a relay protocol version, and protocol 13 predates current protocol 100 by 87 revisions. Stating the assumption explicitly avoids inventing speculative provenance plumbing for dead binaries.
  Date/Author: 2026-11-30 / Parent (after MJ Advisor v2 review)

- Decision: Record per-turn handbacks directly inside `record_subagent_handback_to` (`mj-store/src/database/sessions.rs:767-805`) keyed by `(session_id, carried_command(command_id))` with first-report-wins semantics; use `subagent_turn_handbacks` for duplicate detection; prevent a late handback for an older root command from overwriting a newer `subagent_handbacks` latest row; and have readers accept either `subagent_turn_handbacks` or a matching pre-168 `subagent_handbacks` row as an answer.
  Rationale: Single writer, zero worker round-trip, fixes overwritten-handback loss (`#1717` edge case 1), prevents late-replay clobbering, and keeps pre-upgrade handback-answered wakes from flipping to `unanswered` after migration.
  Date/Author: 2026-11-30 / Parent (after MJ Advisor v2 review)

- Decision: Keep report selection as a query over `session_turn_usage`, identifying wake turns via `carries_mailbox_wake(command_id)` (`mj-core/src/continuation.rs:80-85`), consulting per-turn or pre-168 latest handbacks, and skipping interrupted/unanswered mailbox-only wake attempts.
  Rationale: Avoids a stale mutable `session_report_candidates` row and ensures pre-168 unanswered wakes (which have no `mailbox_delivery_state` row) are still recognized as wakes and never promoted as reports.
  Date/Author: 2026-11-30 / Parent (after MJ Advisor v2 review)

- Decision: Drop unused `coverage_epoch` and `Accepted.summary`. State the lineage rule explicitly: `mailbox_delivery_state` rows are never deleted when a projection is replaced (including create-retry at `mj-controller/src/controller/session_create.rs:245-273`, matching `session_turn_usage` and `mailbox_outbox`), and upserts only fill missing facts; an archive rebuild cannot recreate sidecar rows because the archive stores a materialized session rather than raw observations.
  Rationale: Keeps the schema minimal (no dead columns, no duplicated message text in the sidecar) and matches existing create-retry retention semantics (`session_create.rs:245-273`), which will be explicitly tested.
  Date/Author: 2026-11-30 / Parent (after MJ Advisor v2 review)

- Decision: Deduplicate unanswered-key resend advice atomically inside `enqueue_subagent_reports` (`mj-store/src/database/delegation.rs:225-261, 344-436`) by persisting the exact named `unanswered_event_keys` on `SubagentFinishedReport` (reusing `#1459`'s finish-report scan pattern rather than adding a third table), noting that dedup depends on finish-report outbox rows being retained just as `#1459` already does.
  Rationale: One atomic transaction, zero extra tables, and backwards-compatible on `SubagentFinishedReport` (no `deny_unknown_fields`).
  Date/Author: 2026-11-30 / Parent (after MJ Advisor v2 review)

- Decision: Classify migration 168 as breaking (advancing `MINIMUM_COMPATIBLE_VERSION` to 168 in the same transaction), keep `tool_hook` and `steering` explicitly acknowledged on their `MailboxEventsDelivered` lease acknowledgement, leave `/api/v1` `SessionMessageResponse` untouched, and keep `database/mailbox.rs`'s existing transport type name.
  Rationale: A revision-167 daemon advancing frontiers without populating `mailbox_delivery_state` or `subagent_turn_handbacks` would silently create false `unknown` gaps. Keeping `/api/v1` and transport type names untouched eliminates churn while focusing solely on separating semantic delivery from transport acceptance.
  Date/Author: 2026-11-30 / Parent


## Outcomes & Retrospective

All four milestones are implemented and verified. A real daemon and worker with a fake ACP harness exercised startup and mid-turn mail, multiple keys in an empty wake, restart and relay replay, deduplicated resend advice, and an output-bearing wake. The checkpoint, restart, legacy and failure cases are also covered at the store, controller, worker relay and API boundaries; the complete matrix is in the implementation report. The full core, transcript, store, daemon and server suites passed, as did the selected controller/worker suites, affected-crate clippy, seven web unit tests and 29 deterministic browser tests. The isolated E2E daemon and workers were stopped. Cross-store archives lacking both an outbox row and sidecar cannot enumerate a missing event key; consumers that already know a key treat its absence as unknown. The `/api/v1` response remains unchanged; the finish report's optional key list is consumed through rendered transcript text by the web UI.

Round-1 review fixes distinguish cleared pending mail from accepted mail, retain sender attribution for post-upgrade deliveries, and reserve resend advice for the parent's own messages. The core, transcript, store, and daemon API tests and affected-crate clippy passed after these fixes.

Round-2 fixes align retry receipts with cleared sidecar deliveries and preserve outbox timestamps in chronological delivery listings, including older parent and peer messages. The full store suite, daemon API suite, and affected-crate clippy passed.


## Context and Orientation

Messages sent to a session (parent → child, peer → peer, or worker-local notices such as project-memory sync) cross two boundaries. On the control plane, `mj-daemon/src/server_runtime/api/subagent_input.rs` routes inputs either as direct prompt turns or via the durable `mailbox_outbox` table (`mj-store/src/database/mailbox.rs:8-40, 380-405`). `mj-daemon/src/daemon/mailbox_delivery.rs:250-307` submits outbox rows to the worker via `RelayCommand::DeliverMailboxEvent` with a stable `event_key`, retrying with the same command ID until the worker durably writes `CommandQueued { command: DeliverMailboxEvent { event } }` to its relay journal (`mj-worker/src/relay/commands.rs:1797-1807`). That outbox receipt proves only transport acceptance by the worker, never that the model acted on the message.

On the worker, pending mailbox events are claimed through three journaled paths, all already recorded in protocol 100:
1. **Mailbox wake**: `CommandQueued { command_id, command: RelayCommand::MailboxWake { events } }` claims waking events (`mj-worker/src/relay/commands.rs:1419-1455, 3343-3365`).
2. **Prompt attachment**: `MailboxEventsDelivered { path: Prompt, prompt_command_id: Some(cmd_id), event_keys, .. }` binds events to a prompt turn (`mj-worker/src/relay/commands.rs:2200-2248`).
3. **Tool-hook / steering delivery**: `MailboxEventsDelivered { path: ToolHook, prompt_command_id: None, lease_id, steering, event_keys, .. }` commits leased events only upon explicit hook acknowledgement (`mj-worker/src/relay/commands.rs:3537-3567`; unacknowledged leases return to pending on expiry or restart).

During a turn, `mj-worker/src/acp/drive.rs:106, 320-332` counts agent output via `mj_core::acp::session_update_is_agent_output` (`mj-core/src/acp.rs:412-429`, counting assistant messages, thoughts, and tool calls). At turn completion (`mj-worker/src/acp/session.rs:1053-1055, 1185-1240`), an `EndTurn` with zero counted output is journaled with stop reason `prompt_unanswered` (available since protocol 13 / `#970`), distinct from provider errors and `CommandInterrupted`. When a worker restarts mid-turn, continuation commands encode their root command ID (`mj_core::continuation::carried_command`, `mj-core/src/continuation.rs:19-50`), and `carries_mailbox_wake(command_id)` (`continuation.rs:80-85`) identifies mailbox-wake turns by command ID. When a session is checkpointed with a queued wake and restored (`mj-controller/src/controller/checkpoint/latched.rs:674-714` → `mj-checkpoint/src/checkpoint/restore.rs:69-83` → `mj-worker/src/relay.rs:984-1011`), the restored command keeps the exact original `command_id`.

On the daemon, `mj-transcript/src/projection/observation.rs` transforms relay journal events into a non-serialized `MaterializedSessionMutation` (`mj-core/src/storage.rs:200-225`), which `ProjectionPage::apply` (`mj-store/src/database/materialized.rs:2657-2710`) commits transactionally alongside `session_turn_usage` (`materialized.rs:2892-2896`) and the projection cursor/digest before sending a relay journal ACK. Separately, child MCP `handback` stamps `originating_command_id` on the worker (`mj-worker/src/worker_runtime/subagents.rs:1393-1415`) and commits inside `record_subagent_handback_to` (`mj-store/src/database/sessions.rs:767-805`), which currently stores only one latest row per child.

Today's defects stem from four gaps: `observation.rs` ignores `DeliverMailboxEvent` acceptance (`:309-312`), wake event-key-to-`command_id` links (`:241-255`), and `MailboxEventsDelivered` key/path attribution (`:1014-1030`); `InputProgress` maps outbox acceptance to literal `status: "delivered"` (`subagent_input.rs:1098-1102`); `load_unanswered_wake_report` (`materialized.rs:17-135`) checks only the latest handback row and accepts interrupted wakes as answered; and `enqueue_subagent_reports` (`mj-store/src/database/delegation.rs:344-436`) deduplicates `#1459` failed-delivery notices from prior durable finish-report JSON (`:225-261`) but does not record or exclude already-advised unanswered keys.


## Plan of Work

Work proceeds in four cleanly verifiable milestones with zero wire protocol or archive format changes.

### Milestone 1: Project protocol-100 mailbox facts through `MaterializedSessionMutation`

The goal of Milestone 1 is to capture every journaled mailbox acceptance, carrier-command claim, and explicit hook/steering acknowledgement in the existing daemon-internal projection pipeline without altering relay wire formats or worker binaries.

In `mj-core/src/storage.rs:200-225`, add a `mailbox_deliveries: Vec<MaterializedMailboxDeliveryEvent>` field to `MaterializedSessionMutation` (non-serialized, internal to projection). Define `MaterializedMailboxDeliveryEvent` with three variants (storing no message body text):
- `Accepted { event_key, sender_session_id, from_parent, ordinal }`: emitted by `mj-transcript/src/projection/observation.rs:309-312` when projecting `CommandQueued { command: RelayCommand::DeliverMailboxEvent { event }, .. }`.
- `ClaimedByCommand { event_keys, carrier_command_id, path, ordinal }`: emitted by `mj-transcript/src/projection/observation.rs:241-255` when projecting `CommandQueued { command_id, command: RelayCommand::MailboxWake { events }, .. }` (`path = Wake`, storing `carried_command(&command_id)` and capturing any sender/from_parent metadata not already recorded by `Accepted`), and at `observation.rs:1014-1030` when projecting `MailboxEventsDelivered { path: Prompt, prompt_command_id: Some(cmd_id), event_keys, .. }` (`path = Prompt`).
- `ExplicitlyAcknowledged { event_keys, path, ordinal }`: emitted at `observation.rs:1014-1030` when projecting `MailboxEventsDelivered { path: ToolHook, steering, event_keys, .. }` (`path = Steering` when `steering.is_some()`, else `ToolHook`).

Verify Milestone 1 with `brokk-mj-transcript` unit tests confirming all four paths (`DeliverMailboxEvent`, `MailboxWake`, `Prompt` attachment, `ToolHook` / `Steering` lease ack) emit exact `MaterializedMailboxDeliveryEvent` entries with zero change to existing transcript goldens.

### Milestone 2: Breaking SQLite migration (revision 168), transactional projection, per-turn handbacks, and read-time derivation

The goal of Milestone 2 is to persist projected key-to-carrier facts and per-turn handbacks atomically in SQLite, enforce the lineage retention rule cleanly, and expose one unified read API for delivery status and child report selection.

1. **Breaking migration 168 (`mj-store/src/database.rs`, `mj-store/src/database/schema.rs`)**: Advance schema version and `MINIMUM_COMPATIBLE_VERSION` to `168` in one transaction (O(1) DDL; no startup backfill). Create two tables with `ON DELETE CASCADE` on `sessions` and no evolving enum `CHECK` constraints:
   - `mailbox_delivery_state`: `PRIMARY KEY (session_id, event_key)` storing `sender_session_id`, `from_parent`, `delivery_path`, `carrier_command_id` (root command ID via `carried_command`), `explicitly_acknowledged` (boolean integer, set for `ToolHook` / `Steering`), `accepted_ordinal`, `claimed_ordinal`, and `updated_at_ms`.
   - `subagent_turn_handbacks`: `PRIMARY KEY (session_id, root_command_id)` storing `message` and `recorded_at_ms` (immutable first-report-wins per root command).
2. **Transactional projection in `ProjectionPage::apply` (`mj-store/src/database/materialized.rs:2657-2710`)**: Apply `mutation.mailbox_deliveries` inside the existing page transaction alongside `session_turn_usage` and cursor/digest persistence (so relay ACK can never precede sidecar persistence).
   - **Lineage rule:** `mailbox_delivery_state` rows are **not** deleted when a projection is replaced (including create-retry at `mj-controller/src/controller/session_create.rs:245-273`, where `session_turn_usage` and `mailbox_outbox` already survive, and same-store checkpoint restore/projection replacement at `mj-controller/src/controller/resume/in_place.rs:217-238`, where preserved wake `command_id`s keep their key attribution). Upserts never downgrade an explicit acknowledgement and never reject on a raw ordinal comparison across frontier resets; check whether create-retry redelivers accepted outbox rows to the new worker and, when a key is claimed again by a newer carrier command, let the later `ClaimedByCommand` replace `carrier_command_id` (and cover that in the create-retry test) so the view reports the active attempt rather than an aborted one. Because an archive stores a materialized session rather than raw observations, an archive rebuild into a fresh store cannot recreate missing sidecar rows; those keys explicitly report `unknown`.
3. **Single-writer per-turn handback (`mj-store/src/database/sessions.rs:767-805`)**: Inside `record_subagent_handback_to`'s existing immediate transaction:
   - Normalize `handback.command_id` to `root_id = carried_command(&handback.command_id)`.
   - Perform the "already reported" duplicate check against `subagent_turn_handbacks` for `(session_id, root_id)` (plus the pre-168 latest `subagent_handbacks` row if it matches `root_id`), rather than checking only the latest row.
   - Insert `(session_id, root_id, message, recorded_at_ms)` into `subagent_turn_handbacks` with first-report-wins semantics.
   - Update `subagent_handbacks` (the latest row) using **turn order only** (never `recorded_at_ms`, because a late handback for an older turn has a newer timestamp): update the latest row only when `root_id` is the child's current or most recent turn, preventing a late handback for an older root command from overwriting a newer latest handback.
4. **Unified read-time delivery derivation (`mj-store/src/database/materialized.rs`)**: Implement `load_projected_mailbox_deliveries(conn, session_id)` joining `mailbox_delivery_state` (plus any unprojected `mailbox_outbox` rows) against `session_turn_usage` (matched by `carried_command(usage.command_id) == row.carrier_command_id`, taking the latest causally valid attempt for that root command) and handbacks (`subagent_turn_handbacks` or a matching pre-168 `subagent_handbacks` row):
   - Outbox row not yet accepted into relay → `queued` (or `failed` if outbox recorded terminal transport failure).
   - Outbox row accepted historically before migration 168 (no `mailbox_delivery_state` row) → `unknown` (never `delivered` or `acknowledged`).
   - `mailbox_delivery_state` row with `explicitly_acknowledged == 1` (`tool_hook` / `steering`) → `acknowledged` (with `delivery_path`).
   - `mailbox_delivery_state` row with `carrier_command_id == None` → `accepted`.
   - `mailbox_delivery_state` row with `carrier_command_id == Some(root_id)` (`wake` or `prompt`), under the explicit assumption that no worker below protocol 13 (pre-`#970`) attaches to a revision-168 store:
     - If `subagent_turn_handbacks` or a pre-168 `subagent_handbacks` row matches `(session_id, root_id)` → `acknowledged` (independent of commit ordering between handback and turn completion).
     - Else inspect latest attempt in `session_turn_usage` matching `root_id`:
       - No completed/failed/interrupted row yet → `sent`.
       - Stop reason `prompt_unanswered` → `unanswered`.
       - Normal `EndTurn` completion (not `prompt_unanswered`) → `acknowledged`.
       - Provider/diagnostic error → `failed` (with error summary).
       - Cancelled, interrupted, or worker lost → `unknown` (never auto-redelivered).
5. **Fixed report-turn query over `session_turn_usage` (`mj-store/src/database/materialized.rs`)**: Replace `load_unanswered_wake_report` (`materialized.rs:17-135`) with `load_child_report_view(conn, session_id)` scanning `session_turn_usage` descending:
   - Identify mailbox-only wake turns via `carries_mailbox_wake(&usage.command_id)` (`mj-core/src/continuation.rs:80-85`) so pre-168 unanswered wakes (lacking sidecar rows) are still classified as wakes and never promoted as reports.
   - Check whether a wake turn has a handback in `subagent_turn_handbacks` **or** in the pre-168 `subagent_handbacks` latest row for `carried_command(&usage.command_id)`.
   - Skip a mailbox-only wake turn when it is unanswered (`prompt_unanswered` with no handback) **or** when it was interrupted/cancelled (`Interrupted` / worker restart mid-wake, solving edge case 3) without output or handback.
   - Stop at the first substantive turn (any ordinary user/sub-agent prompt — even if it failed without output — or any output-bearing/handback-bearing wake).
   - Within that exact turn's span, read its handback (`subagent_turn_handbacks` or pre-168 `subagent_handbacks`) or `last_materialized_agent_message_within` (`materialized.rs:468`). If a completed turn produced only thoughts/tools with no final agent message and no handback, return `final_message: None` so readers report that explicitly rather than importing unrelated earlier text.

Verify Milestone 2 with `brokk-mj-store` tests covering migration 167 → 168 and revision-167 refusal, idempotent duplicate page replay, restart-after-commit-before-ACK, create-retry survival of sidecar rows (`session_create.rs:245-273`), worker-origin events with no outbox row, >512 keys / >64 outbox rows, overwritten handback preserving earlier turn's answer, late handback for an older root command not clobbering newer latest handback, pre-168 latest-handback compatibility, pre-168 unanswered wake skipped via `carries_mailbox_wake`, worker restart mid-wake skipping `Interrupted` wake, ordinary empty prompt failure replacing prior report, completed thought/tool-only turn returning `final_message: None`, and same-store checkpoint restore retaining wake keys.

### Milestone 3: Unified surface cutover, `#1459`-style transactional notice dedup, and deletion of `#1705` heuristics

The goal of Milestone 3 is to point every consumer at `load_projected_mailbox_deliveries` and `load_child_report_view`, prevent repeated resend advice across finishes, and delete `#1705`'s heuristic code.

1. **`InputProgress` (`mj-daemon/src/server_runtime/api/subagent_input.rs:983-1213`)**: Replace `row.accepted => status: "delivered"` (`:1098-1102`) with `load_projected_mailbox_deliveries`, exposing honest states (`queued`, `accepted`, `sent`, `acknowledged`, `unanswered`, `failed`, `unknown`) and `delivery_path` while preserving direct-turn non-mailbox deliveries and transport failure display. Ignore stale older `SubagentCompletion.input_delivery` entries that falsely claimed `delivered` for mailbox messages.
2. **`list_agents`, finish notifications, and `#1459`-style notice dedup (`mj-daemon/src/server_runtime/api.rs`, `mj-core/src/mailbox.rs`, `mj-store/src/database/delegation.rs`)**:
   - Update `ChildProgress` (`api.rs:2370, 2392, 2792-3008, 4113-4193`) to read `load_child_report_view` and `load_projected_mailbox_deliveries`. Keep child state (`completed` vs `failed`) tied to the substantive turn while displaying unanswered deliveries separately, and keep `report_turn_ended` (`api.rs:3494-3519`) and `mj-core/src/subagent.rs:1725-1759` reminder/hold policy intact.
   - Add an optional `#[serde(default, skip_serializing_if = "Vec::is_empty")] unanswered_event_keys: Vec<String>` field on `SubagentFinishedReport` (`mj-core/src/mailbox.rs:186-218, 640-665`, which has no `deny_unknown_fields`) and update `SubagentFinishedReport` rendering to distinguish all projected states and emit resend advice for each newly unanswered key.
   - Inside `enqueue_subagent_reports`'s existing atomic SQLite transaction (`mj-store/src/database/delegation.rs:225-261, 344-436`), scan prior durable finish reports for `unanswered_event_keys` (reusing the exact `failures_listed_in_reports` pattern from `#1459` and keeping `#1459` untouched — noting that dedup relies on finish-report outbox rows being retained, just as `#1459` already does), filter out already-advised keys, persist the newly advised keys on the enqueued `SubagentFinishedReport`, and commit atomically with the outbox row and `reported_finish`. `list_agents` continues to show all unanswered deliveries, while each finish notice advises only keys not yet told to that parent.
3. **`send_message` MCP receipt (`mj-daemon/src/server_runtime/api.rs:6755-6783`, `mj-core/src/subagent.rs:850-895`)**: Expose stable `event_key` and projected status (`queued`/`accepted`, never `delivered`) in the dynamic MCP JSON response while leaving `/api/v1` `SessionMessageResponse` (`mj-server/src/server/api/types.rs:49-65`, `#[serde(deny_unknown_fields)]`) completely unchanged.
4. **Mandatory `#1705` deletions**:
   - Delete `UnansweredWakeReport`, `wake_answered`, `load_unanswered_wake_report`, `load_unanswered_wake_report_from`, and `ordered_messages` from `mj-store/src/database/materialized.rs:3-135`.
   - Delete `load_unanswered_wake_reports` (`mj-daemon/src/server_runtime/api.rs:3948-4001`), heuristic `wake_answered` (`api.rs:2538-2545`), ad-hoc warning construction (`api.rs:4164-4191`), and superseded `ChildProgress` override fields.
   - Update `unanswered_wake_reads_prior_turn_and_all_message_keys_from_the_store` (`mj-store/src/database/tests.rs:10125+`), `unanswered_wake_notice_retains_the_report_and_names_the_messages` (`api/tests.rs:10048`), and `unanswered_wake_handback_counts_as_an_answer` (`api/tests.rs:10146`) to assert the same behavior against the unified projection API, preserving their `#1705` hard-won annotations.

### Milestone 4: Full acceptance matrix, real-worker fake-ACP end-to-end tests, web suites, and workspace validation

Prove every scenario from `#1717`'s issue body and review comment at real worker, relay, SQLite, HTTP, and web boundaries:
1. Real worker with fake ACP bridge receives a spawn prompt (output + `EndTurn`), then a mid-prompt queued message and a startup-race mailbox message share an empty `EndTurn` wake. Assert separate original report and both named `unanswered` keys in parent finish notice and `list_agents`, resend advice emitted once, no duplicate delivery after daemon restart or relay replay, and a follow-up resend whose wake is also empty names only the new key on the second finish notice while `list_agents` lists all unanswered keys.
2. Cover output-bearing wake (`acknowledged` + updated report), empty wake answered by handback surviving a subsequent handback overwrite (plus pre-168 latest-handback fallback), failed wake (`failed`) vs cancelled/lost worker (`unknown`), historical pre-168 outbox row (`unknown`, never `delivered`/`acknowledged`), hook lease ack/timeout and steering ack (`acknowledged` with path), multiple keys in one wake, later ordinary prompt failing without output replacing old report, completed thought/tool-only turn reporting no final message, same-store checkpoint save/restore preserving queued wake keys (and cross-store archive without sidecar reporting `unknown`), create-retry preserving sidecar rows, worker restart mid-wake followed by empty continuation keeping earlier substantive report, worker-origin event with no outbox row, and strict v1 `SessionMessageResponse` decoding unchanged.
3. Run the web unit and deterministic browser suites to validate the shared `SubagentFinishedReport` wire type.


## Concrete Steps

All commands run from the repository root with normal Cargo build storage (do not redirect Cargo target paths into `/tmp`, and run Cargo outside the restricted sandbox where required). Workspace package names use the `brokk-` prefix.

After Milestone 1:

    cargo test -p brokk-mj-transcript golden_mailbox_delivery_transcript
    cargo test -p brokk-mj-transcript mailbox_delivery

After Milestone 2:

    cargo test -p brokk-mj-store mailbox_delivery_state
    cargo test -p brokk-mj-store migration_168
    cargo test -p brokk-mj-store unanswered_wake

After Milestone 3 and Milestone 4:

    cargo test -p brokk-mj-core -p brokk-mj-transcript -p brokk-mj-store -p brokk-mj-controller -p brokk-mj-daemon -p brokk-mj-worker-runtime -p brokk-mj-server
    cargo clippy -p brokk-mj-core -p brokk-mj-transcript -p brokk-mj-store -p brokk-mj-controller -p brokk-mj-daemon -p brokk-mj-worker-runtime -p brokk-mj-server --all-targets -- -D warnings
    cargo fmt --all -- --check

Run the web unit and deterministic browser suites from `tests/e2e/web` (shared `SubagentFinishedReport` wire type):

    node --test *.unit.test.mjs
    npx playwright test --project deterministic

And run the isolated real-worker end-to-end check against the built debug binaries from the repository root (clearing inherited `MJ_CONFIG_DIR`, `MJ_DATA_DIR`, and `MJ_SESSION_ID`, and stopping the isolated test daemon afterward):

    python3 tests/e2e/delegation.py --mj <debug-mj-binary> --worker <debug-worker-binary> --instance issue-1717-e2e --unanswered-wake-only

Expected output: every Rust, web, and isolated E2E test suite exits `0` with `0 failed`; clippy and `cargo fmt --all -- --check` exit `0` cleanly.


## Validation and Acceptance

Acceptance requires observing every contract end-to-end:
1. `InputProgress` never reports `delivered` for an outbox row that was merely accepted by the worker; it reports `queued`, `accepted`, `sent`, `acknowledged`, `unanswered`, `failed`, or `unknown` from the single projected view.
2. Sending messages that share an empty `EndTurn` wake surfaces each exact `event_key` as `unanswered` in `InputProgress`, `list_agents`, and the parent finish notification, preserves the prior substantive report verbatim, and emits resend advice for each key once; resending creates a new key and a second empty finish advises only the new key.
3. Answering a wake via MCP `handback` keeps that wake `acknowledged` even after a later turn writes a newer handback; pre-168 handbacks stored only in `subagent_handbacks` continue to count as answers after upgrade, and a late handback for an older root command cannot overwrite a newer `subagent_handbacks` row.
4. Same-store checkpoint save and restore of a queued mailbox wake retains its exact `event_key` attribution via the preserved `command_id` without changing `CanonicalQueuedPrompt`, create-retry preserves sidecar rows alongside `session_turn_usage`, and cross-store imports lacking sidecar rows honestly report `unknown`.
5. Restarting a worker mid-wake followed by an empty continuation marks the interrupted attempt `unknown` and keeps the earlier substantive report rather than selecting the `Interrupted` turn.
6. A later ordinary prompt that fails without output replaces the earlier report with that failure, a completed thought/tool-only turn explicitly reports no final message rather than reading older text, and pre-168 unanswered wakes continue to be recognized via `carries_mailbox_wake`.
7. Revision-167 binaries refuse a migrated revision-168 store cleanly, historical pre-168 rows expose `unknown`, `/api/v1` `SessionMessageResponse` remains strictly unchanged, and web unit + deterministic browser tests pass with the optional `SubagentFinishedReport.unanswered_event_keys` field.


## Idempotence and Recovery

`ProjectionPage::apply` verifies ordinal contiguity and digest chains before committing `mailbox_delivery_state` alongside `session_turn_usage` and the projection cursor, and acknowledges the relay journal only after commit. A crash after commit and before ACK replays idempotently (`AlreadyApplied`); a crash before commit replays cleanly on reconnect. `mailbox_delivery_state` upserts fill missing facts monotonically without deleting rows on projection replacement. `subagent_turn_handbacks` uses first-report-wins keyed by `(session_id, carried_command(command_id))`, so handback retries are idempotent and commit order relative to turn completion cannot race read-time derivation. `enqueue_subagent_reports` selects untold keys, writes the durable finish report containing those keys, and updates `reported_finish` in one SQLite transaction, so crashes before enqueue never suppress advice and retries never duplicate it.


## Artifacts and Notes

Verified source pointers (`HEAD` `91a4916b9`):
- Relay observations & continuation: `mj-core/src/relay/snapshot.rs:103-112, 1335-1341, 1442-1460, 1539-1557`, `mj-core/src/continuation.rs:19-50, 80-85`, `mj-core/src/storage.rs:200-225`
- Transcript projection: `mj-transcript/src/projection/observation.rs:241-255, 309-312, 442-490, 545-555, 1014-1030`
- Worker relay, ACP & subagents: `mj-worker/src/relay/commands.rs:1419-1455, 1797-1807, 2200-2248, 3343-3365, 3537-3567`, `mj-worker/src/relay.rs:984-1035`, `mj-worker/src/acp/session.rs:1053-1055, 1185-1240`, `mj-worker/src/worker_runtime/subagents.rs:1393-1415`
- Checkpoint, restore & resets: `mj-core/src/archive.rs:760-770`, `mj-controller/src/controller/checkpoint/latched.rs:674-714`, `mj-checkpoint/src/checkpoint/restore.rs:69-83`, `mj-controller/src/controller/session_create.rs:245-273`, `mj-controller/src/controller/resume/in_place.rs:217-238`
- Store, projection & delegation: `mj-store/src/database.rs:34-36`, `mj-store/src/database/schema.rs:10, 49-70, 409-433`, `mj-store/src/database/mailbox.rs:8-40, 380-405`, `mj-store/src/database/materialized.rs:3-135, 468, 2657-2710, 2892-2896`, `mj-store/src/database/sessions.rs:767-805`, `mj-store/src/database/delegation.rs:225-261, 344-436`
- Daemon & API: `mj-daemon/src/server_runtime/api/subagent_input.rs:983-1213`, `mj-daemon/src/server_runtime/api.rs:1362-1382, 2166-2205, 2370-2392, 2538-2545, 2792-3008, 3494-3519, 3936-4001, 4113-4193, 6755-6783`, `mj-core/src/mailbox.rs:186-230, 640-665`, `mj-core/src/subagent.rs:850-895, 1515-1529, 1725-1759`, `mj-server/src/server/api/types.rs:49-65`


## Interfaces and Dependencies

In `mj-core/src/storage.rs`, define the daemon-internal projection event carried on `MaterializedSessionMutation`:

    #[derive(Debug, Clone, Copy, PartialEq, Eq)]
    pub enum ProjectedMailboxPath {
        Wake,
        Prompt,
        ToolHook,
        Steering,
    }

    #[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
    #[serde(rename_all = "snake_case")]
    pub enum ProjectedMailboxStatus {
        Queued,
        Accepted,
        Sent,
        Acknowledged,
        Unanswered,
        Failed,
        Unknown,
    }

    #[derive(Debug, Clone, PartialEq, Eq)]
    pub enum MaterializedMailboxDeliveryEvent {
        Accepted {
            event_key: String,
            sender_session_id: Option<String>,
            from_parent: bool,
            ordinal: u64,
        },
        ClaimedByCommand {
            event_keys: Vec<String>,
            carrier_command_id: String,
            path: ProjectedMailboxPath,
            ordinal: u64,
        },
        ExplicitlyAcknowledged {
            event_keys: Vec<String>,
            path: ProjectedMailboxPath,
            ordinal: u64,
        },
    }

In `mj-store/src/database/materialized.rs`, expose the single projected delivery and report read API (replacing `load_unanswered_wake_report`):

    pub struct ProjectedMailboxDelivery {
        pub event_key: String,
        pub sender_session_id: Option<String>,
        pub from_parent: bool,
        pub delivery_path: Option<mj_core::storage::ProjectedMailboxPath>,
        pub status: mj_core::storage::ProjectedMailboxStatus,
        pub carrier_command_id: Option<String>,
        pub accepted_ordinal: Option<u64>,
        pub reason: Option<String>,
    }

    pub struct ChildReportView {
        pub command_id: String,
        pub outcome: mj_core::state::TurnOutcome,
        pub turn_start_position: u64,
        pub completed_ordinal: u64,
        pub final_message: Option<String>,
        pub handback: Option<mj_core::subagent::SubagentHandback>,
    }

    pub fn load_projected_mailbox_deliveries(
        conn: &rusqlite::Connection,
        session_id: &str,
    ) -> Result<Vec<ProjectedMailboxDelivery>>

    pub fn load_child_report_view(
        conn: &rusqlite::Connection,
        session_id: &str,
    ) -> Result<Option<ChildReportView>>

---

Revision note (2026-11-30, v3): Applied all six MJ Advisor v2 sign-off edits: identify wake turns via `carries_mailbox_wake(command_id)` so pre-168 unanswered wakes are never misclassified as substantive; accept pre-168 `subagent_handbacks` latest row alongside `subagent_turn_handbacks` as an answer; check duplicates in `record_subagent_handback_to` against `subagent_turn_handbacks` and prevent late older-turn handbacks from clobbering a newer latest row; dropped unused `coverage_epoch` and `Accepted.summary`, stating the single-sentence lineage rule (preserve sidecar across projection replacement and create-retry); replaced the undefined post-`#970` provenance branch with the explicit protocol >= 13 assumption; documented `SubagentFinishedReport`'s compatibility and retention dependency; and added web unit + deterministic browser validation for the shared wire type.
