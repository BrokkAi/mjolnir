# Count review rounds and gate further review or override on supervisor check-in

This ExecPlan is a living document maintained according to `.agents/PLANS.md`. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

## Purpose / Big Picture

Before this change, an agent that owns a workspace (either a top-level user-created session or a managed orchestrator sub-agent) can grind through four to eight consecutive before-push code-review rounds without knowing how many rounds have elapsed or stepping back to question its design. Every findings verdict ends by telling the agent to fix the rest, commit, and call `request_review` again, and a contradicting paragraph in `AGENTS.md` still encourages overriding remaining P2 findings after two or three rounds to exit the loop. Even when an agent realizes a design rethink is warranted, nothing pushes it to check in with the human user (for a top-level session) or its parent session (for an orchestrator) before tearing up the implementation or overriding real bugs.

After this change, Mjolnir tracks consecutive completed non-clean review rounds per session and repository worktree root, prints the round count on every completed findings verdict, and arms a check-in gate on the third consecutive non-clean verdict (and every three rounds after an approved check-in). When the gate arms, the verdict drops its automatic fix-and-re-review footer and instructs the agent to stop, gather the evidence across rounds, and check in for approval even if the agent already believes a design rethink is warranted: a top-level session reports to the user and ends its turn (triggering normal dashboard `NeedsInput` attention), while a sub-agent with `handback` hands back its evidence and recommendation to its parent via `handback`. While the gate is armed, both `request_review` and `override_review` refuse for any gated worktree root with an actionable message naming the root and round count. As soon as a human prompt reaches a top-level session (or a parent message—or direct human prompt—reaches an orchestrator), the gate clears and gives the session three more rounds before the next check-in. A clean verdict or a real `set_baseline` advance resets the worktree's chain to zero.

## Progress

- [x] (2026-12-04 16:00Z) Read issue #1737 and earlier discussion, mapped `mj-review-host`, `mj-store`, `mj-core`, `mj-daemon`, `mj-server`, and standing instruction goldens via read-only reconnaissance.
- [x] (2026-12-04 16:11Z) Claimed GitHub issue #1737 (`agent-in-progress` and self-assigned) and settled the revised design with the user: arm on round 3, gate both `request_review` and `override_review`, drop the reviewer design-change question and separate notification pipe.
- [x] (2026-12-04 16:24Z) Authored the initial ExecPlan, revised it to DRY human prompt submission into `RuntimeState::submit_human_prompt`, and received MJ Advisor's consolidated review.
- [x] (2026-12-04 16:35Z) Applied all eleven MJ Advisor corrections and simplifications to this ExecPlan (dropping relay protocol 105, `SaveAck`/rollback, `leaving_row` skip, `DeliveryUndo` changes, `checkin_target` caching, and pre-77 special-casing; narrowing startup check-in to `StartupStep::Prompt` only; moving parent hook to `deliver_to_own_child`; simplifying chain state to `round` + `checked_in_round` + `last_counted_review_id`; splitting `submit_human_prompt` into its own preparatory commit).
- [x] (2026-12-04 16:41Z) Confirmed open judgment calls A, B, and C with Jonathan Ellis ("go") and began Milestone 1.
- [x] (2026-12-04 16:50Z) Milestone 1 (Commit 1, `9b9ca73a7`): Landed behavior-preserving `RuntimeState::submit_human_prompt` DRY refactor across all four human prompt surfaces (leaving `inherited_draft` in each caller to preserve exact error/in-memory semantics, and taking `&SessionHandle` cleanly).
- [x] (2026-12-04 17:00Z) Milestone 2: Persisted per-worktree `ReviewChainState` in `TurnReviewState` with compatible schema revision 175 (floor 173, checking existing column for revision-rewound fixtures), updated `HostState::adopt`, and verified core storage (10 passed), schema (77 passed), and store review-state + older-writer preservation (2 passed).
- [x] (2026-12-04 17:22Z) Milestone 3: Added `ReviewCheckinTarget` and optional `ReviewPassEvidence` (`chain_round`, `checkin`), stamped target in `ControllerEnvironment::enqueue_verdict` from `record.handback_tool`, updated `describe_mailbox_event` with round headers and User/Parent STOP blocks, and extended `mj-core/tests/golden/mailbox-events.txt` (8 mailbox tests passed).
- [x] (2026-12-04 17:22Z) Milestone 4: Wired round counting, `request_review` and `override_review` gating, clean/baseline reset, and non-awaited `RecordSupervisorCheckin` in `mj-review-host`; connected the two daemon check-in funnels (`RuntimeState::submit_human_prompt` and `deliver_to_own_child`); updated `AGENTS.md`, `session_instructions.rs`, and goldens; verified host (100), daemon API (139), startup/peer/brief (8), HTTP withdrawal (1), worker-runtime (3), and staging (160/1 ignored) tests plus `mbx fmt` and all-target per-crate `mbx clippy`.
- [ ] Milestone 5: Run post-polish review-host verification, commit Milestones 2-4 on `master`, request before-push review, and push to `origin/master`.

## Surprises & Discoveries

- Observation: `prepare_review_or_report` in `mj-daemon/src/daemon/mailbox_delivery.rs:491-504` already renders every `MailboxEventBody::ReviewVerdict` to `PlainText` on the daemon for every worker regardless of relay protocol version.
  Evidence: Line 496 matches `MailboxEventBody::ReviewVerdict { .. } => true` unconditionally. No relay protocol bump, no `minimum_relay_protocol` change, and no older-worker fallback test are needed; keeping `chain_round` and `checkin` inside permissive `ReviewPassEvidence` is still required so the durable `mailbox_outbox` row re-renders identically on redelivery while older daemons on the same SQLite store ignore the unknown keys.

- Observation: `MailboxEventBody` in `mj-core/src/mailbox.rs:246-248` carries `#[serde(deny_unknown_fields)]`, whereas `ReviewVerdict` and `ReviewPassEvidence` in `mj-core/src/review/verdict.rs:9-52` do not.
  Evidence: Adding a sibling field directly on `MailboxEventBody::ReviewVerdict` would cause an older daemon on compatible schema floor 173 to fail decoding stored `mailbox_outbox.event_json`, whereas optional fields inside `ReviewPassEvidence` (`#[serde(default, skip_serializing_if = "Option::is_none")]`) are ignored by older daemons.

- Observation: `save_turn_review_state_with` in `mj-store/src/database/turn_reviews.rs:582-621` uses an explicit-column `INSERT` (10 columns) with `ON CONFLICT(session_id) DO UPDATE SET ...` (9 columns), not `INSERT OR REPLACE`, and `HostState::adopt` in `mj-review-host/src/review_host/state.rs:109-123` explicitly copies fields of `TurnReviewState`.
  Evidence: Older daemons leave a new nullable `review_chains TEXT` column untouched on conflict update and ignore it on explicit-column SELECT (`turn_reviews.rs:84-114`), so schema revision 175 keeps compatibility floor 173. `adopt` must explicitly copy `review_chains: loaded.review_chains.clone()`, and there is no existing older-writer preservation test for `turn_review_state` today so we add one.

- Observation: `submit_startup_prompt` in `mj-daemon/src/daemon/state.rs:2072` is NOT human-only.
  Evidence: It has three callers: `StartupStep::Prompt` (`state.rs:1791-1807`, produced only by TUI `terminal_queue_startup_prompt` in `terminal_operations.rs:160`, never by Move or quota recovery), `StartupStep::ApiPrompt` (`state.rs:1821-1829`, a sub-agent child's initial brief), and `deliver_queued_session_message` (`state.rs:2064`, a rendered peer `SessionMessage` fallback). Only the `StartupStep::Prompt` arm may enter `submit_human_prompt`; `ApiPrompt` and peer `SessionMessage` stay on raw submission so briefs and peer messages never clear check-in.

- Observation: `ControllerEnvironment::enqueue_verdict` in `mj-daemon/src/review_host/controller_environment.rs:108-122` already runs on the blocking delivery pool and calls `mj_controller::database::load_subagent(session_id)`.
  Evidence: Stamping `ReviewCheckinTarget::Parent` (when `record.handback_tool` is true) vs `ReviewCheckinTarget::User` right inside `enqueue_verdict` avoids adding a new trait method to `ReviewEnvironment`, avoids caching role across `load_state` and `active_groups()`, and avoids ever touching SQLite on the review-host actor task.

- Observation: `commit_delivery` in `mj-review-host/src/review_host/resolve.rs:423-429` inserts the mailbox verdict row before calling `close_review`, and `enqueue_mailbox_event` in `mj-store/src/database/mailbox.rs:139-143` commits and notifies the delivery loop immediately.
  Evidence: An agent can already receive and react to a round-3 verdict while `slot.leaving_row` is still true, so skipping `leaving_row` roots in `RecordSupervisorCheckin` would discard a real reply and strand the gate. Likewise, `enqueue_parent_message` has no "after insert, before wake" seam, and older or colocated children take different routes in `deliver_to_own_child` (`subagent_input.rs:381`), so firing the non-awaited check-in right at `deliver_to_own_child` before route selection covers all three parent-delivery paths cleanly.

- Observation: `handback` blocks while a worker child has an open or unknown review, but allows handback once a review verdict has closed and no child workers remain live.
  Evidence: `mj-daemon/src/server_runtime/api.rs:2299-2324` refuses `handback` only for `ChildReview::Open` or `ChildReview::Unknown`, or when an orchestrator still has active child workers. Once the round-3 findings verdict settles and closes the open review, an orchestrator can immediately call `handback` to escalate to its parent; parking preserves the Git workspace and `turn_review_state`, and the parent's `send_message` reply unparks it with both intact.

## Decision Log

- Decision: Drop the reviewer "did the author change the design?" question, synthetic local-patch finding, and separate dashboard/parent notification channel from issue #1737; replace them with a deterministic per-worktree round counter, role-aware STOP verdict, and a check-in gate on `request_review` and `override_review` unlocked by real user or parent replies.
  Rationale: The user wants a strong practical push rather than a brittle "bulletproof" detector, and explicitly wants top-level sessions to check in with the user (and orchestrators with their parent) for approval with evidence even when the agent itself agrees a design rethink is needed. Checking in before redesigning makes a post-hoc reviewer diff check unnecessary, preserves the plain-text reviewer contract, and reuses existing dashboard `NeedsInput` attention and orchestrator `handback`.
  Date/Author: 2026-12-04, Jonathan Ellis & parent session.

- Decision: Arm the check-in gate on the 3rd consecutive completed non-clean verdict (`REVIEW_CHECKIN_INTERVAL = 3`), and re-arm every +3 rounds after each accepted check-in. Represent per-root chain state with three fields only: `round`, `checked_in_round`, and `last_counted_review_id`, with one derived predicate `is_armed() = round.saturating_sub(checked_in_round) >= REVIEW_CHECKIN_INTERVAL` and check-in setting `checked_in_round = round` on armed roots only.
  Rationale: Directly enforces "after three rounds" while eliminating two redundant fields (`awaiting_checkin` and `next_checkin_round`) that previously had to stay synchronized and required zero-initialization handling.
  Date/Author: 2026-12-04, Jonathan Ellis & MJ Advisor review.

- Decision: Gate both `request_review` and `override_review` while any covered root is armed, using role-neutral refusal text (`"follow the round-N verdict: report to the user and end your turn (an answer to a question tool does not resume reviews), or hand back to your parent if you are a sub-agent"`), and apply per-root gating uniformly across all worker protocol versions (no pre-77 special case).
  Rationale: Live bifrost transcripts showed agents overriding P2 findings to exit long review loops; gating both closes that escape hatch. Role-neutral refusal wording lets the review-host actor avoid knowing or caching session roles entirely. An armed root A should never block an unrelated root B on any worker.
  Date/Author: 2026-12-04, Jonathan Ellis & MJ Advisor review.

- Decision: Count only completed `Findings` verdicts (`verdict.is_complete() && matches!(verdict, ReviewVerdict::Findings { .. })`), never `Failed` or incomplete verdicts where a reviewer crashed or disconnected. Deduplicate retries solely with `last_counted_review_id` plus `last_counted_armed: bool` (captured when `last_counted_review_id` is first counted), and leave `DeliveryUndo` unchanged.
  Rationale: Operational reviewer failures are retried and are not evidence of design fragility. Keeping the increment across a failed delivery and deduplicating via `last_counted_review_id` prevents double-counting on retry while avoiding snapshot rollback clobbering a check-in that arrived while delivery retried. Storing `last_counted_armed` ensures that if `enqueue_verdict` succeeded on an armed round (e.g. round 3) and `close_review` failed, and a supervisor check-in cleared `is_armed()` before the retry (even across a daemon restart), `verdict_events` re-emits the exact same `evidence.checkin` payload for that `review_id` so `enqueue_mailbox_event_with`'s strict `original.body == event.body` check accepts the retry cleanly instead of looping forever. Clean verdicts already clear `declined_findings` without undo because worker approval is real; clearing `review_chains` in `advance_review_bases` matches that exact model.
  Date/Author: 2026-12-04, parent session, MJ Advisor review, & Round 2 P1 review fix.

- Decision: Keep `chain_round` and `checkin` inside `ReviewPassEvidence` with NO relay protocol bump (no protocol 105). Stamp `ReviewCheckinTarget::Parent` (iff `record.handback_tool` is true) vs `ReviewCheckinTarget::User` inside `ControllerEnvironment::enqueue_verdict` when serializing armed verdicts.
  Rationale: `prepare_review_or_report` already renders every `ReviewVerdict` to `PlainText` on the daemon for all workers, so no protocol bump is needed; keeping the fields in permissive `ReviewPassEvidence` preserves floor-173 downgrade compatibility and deterministic redelivery rendering. Using `record.handback_tool` matches the verdict's `handback` instruction, and stamping inside `enqueue_verdict` reuses its existing `load_subagent` call with zero extra trait methods or actor DB lookups.
  Date/Author: 2026-12-04, MJ Advisor review.

- Decision: Trigger `RecordSupervisorCheckin` with a synchronous, non-awaited send on the review host's unbounded event channel—no `SaveAck`, no snapshot rollback, no `leaving_row` skip—only after first acceptance of a human prompt or parent reply, and only queue an ordinary save when at least one armed root changed. Specifically: in `RuntimeState::submit_human_prompt`, capture `prior_ordinal` from `handle.view().snapshot` (`applied_event_ordinal`, defaulting to 0) before `handle.submit(...)`, and call `record_supervisor_checkin` only after `handle.submit(...)` succeeds with `ordinal > prior_ordinal`; in `deliver_subagent_input`, call `record_supervisor_checkin` in `enqueue_parent_message` only when `enqueued.inserted()` (`Enqueued::Inserted`), and on the legacy turn route only after `handle.submit(...)` succeeds with `ordinal > prior_ordinal` (after existing `prompt_acceptance` replay checks).
  Rationale: Awaiting the review host from human prompt paths would stall interactive prompts behind review-host startup deferral, lazy loads, and the persistence FIFO, and rolling back a snapshot on a failed ack can clobber events processed between the optimistic mutation and the failed save. Moving the non-awaited send to post-acceptance (gated on `ordinal > prior_ordinal` / `enqueued.inserted()`) fixes the before-push review finding that failed submissions or command-ID/request-ID replays could unlock an armed gate without delivering any new user or parent response, while remaining non-awaited and FIFO-ordered ahead of subsequent review requests. Dropping the `leaving_row` skip prevents discarding a real reply that arrived after mailbox insert but before `close_review`. If a crash drops an unflushed check-in save, the gate stays armed and the person replies once more.
  Date/Author: 2026-12-04, MJ Advisor review, refined after before-push review Round 1.

- Decision: Land `RuntimeState::submit_human_prompt` as a standalone behavior-preserving preparatory commit (Milestone 1) funneling TUI chat prompts, Web/Phone `ControllerAction::Prompt`, TUI-queued `StartupStep::Prompt`, and HTTP/CLI `submit_prompt` (which retains `history_text: None` mode because it records prompt history before `held.release()` so withdrawn prompts stay in history). Keep `StartupStep::ApiPrompt`, peer `SessionMessage` fallback, and `deliver_session_message` outside this funnel. Place the parent-reply check-in hook at the top of `deliver_to_own_child` before route selection.
  Rationale: Separating the DRY refactor keeps any prompt-path regression cleanly bisectable from #1737. Putting the parent hook at `deliver_to_own_child` covers modern mailbox delivery, legacy prompt fallback for older workers, and colocated `peer_accepted` in one call. Direct human prompts sent to an orchestrator through `submit_human_prompt` also release its gate because a human outranks the parent.
  Date/Author: 2026-12-04, Jonathan Ellis & MJ Advisor review.

- Decision: Do not gate `run_review_off` (`ReviewTrigger::Off`).
  Rationale: Only the user can disable push review; refusing `request_review` when the user turned review off would violate the "never leave the user stuck" rule.
  Date/Author: 2026-12-04, parent session.

- Decision (Call A, confirmed): Do not hook question-tool / elicitation answer routes (`terminal_operations.rs:212-236`, `actions.rs:374-398`, HTTP `terminal_operations.rs:326`) to release the gate; explicitly state in the STOP verdict and refusal messages to end the turn with the report and that an answer to a question tool does not resume reviews.
  Rationale: Hooking the three elicitation answer routes would also count unrelated permission grants as review check-ins. Clear STOP wording guides top-level agents to end their turn directly so normal `NeedsInput` attention fires and the user's reply unlocks the gate.
  Date/Author: 2026-12-04, MJ Advisor recommendation, confirmed by Jonathan Ellis.

- Decision (Call B, confirmed): Accept that a review chain outlives work finished solely by `override_review` unless the agent calls `set_baseline`; explain what a chain spans in the round header/instructions and tell agents in `REVIEW_SERVER_INSTRUCTIONS` to call `set_baseline` after pushing overridden work.
  Rationale: `override_review` deliberately leaves the review base unchanged (`override_push.rs:186-215`) and `git push` does not move it. Accepting this (and the corollary that overriding everything plus `set_baseline` resets the counter once unlocked) keeps the mechanism simple and fits a non-airtight push.
  Date/Author: 2026-12-04, MJ Advisor recommendation, confirmed by Jonathan Ellis.

- Decision (Call C, confirmed): Document without fixing two accepted consequences of a non-airtight gate: (1) a top-level helper session created without a `SubagentRecord` has no parent record so it escalates to the user, and (2) an agent with CLI/API access can technically release its own gate via `mj prompt` or a senderless `/message`.
  Rationale: Manual top-level helpers are being phased out in favor of orchestrators, and closing self-prompting would require agent-vs-human auth beyond this feature's scope.
  Date/Author: 2026-12-04, MJ Advisor recommendation, confirmed by Jonathan Ellis.

## Outcomes & Retrospective

Milestones 1 through 4 are implemented and verified. Commit 1 (`9b9ca73a7`) unified all four genuine human-prompt surfaces into `RuntimeState::submit_human_prompt` without changing behavior while keeping `StartupStep::ApiPrompt` and peer `SessionMessage` separate. Milestones 2 through 4 added compatible schema revision 175 (`review_chains` on `turn_review_state`, floor unchanged at 173, with column-existence guard for revision-rewound fixtures and an older-writer preservation test), per-root round counting with idempotent `last_counted_review_id`, `ReviewPassEvidence` round/check-in metadata stamped by `ControllerEnvironment::enqueue_verdict` from `record.handback_tool`, role-tailored STOP verdict rendering (no relay protocol bump needed), gating on both `request_review` and `override_review` while armed, non-awaited supervisor check-in release on `submit_human_prompt` and `deliver_to_own_child`, and aligned standing instructions and goldens.

Remaining: commit Milestones 2–4, pass `request_review`, push to `origin/master`, and check master CI.

## Context and Orientation

Mjolnir splits control-plane state and data-plane execution across a few Rust crates in this repository:

The **daemon** (`mj-daemon`, exposing HTTP routes through `mj-server` and sharing persistence through `mj-store` and `mj-controller`) is the control plane. It owns the SQLite database, session records, sub-agent hierarchy records, mailbox delivery, and the single serialized **review host** (`TurnReviewHost` in `mj-review-host`, instantiated once in `mj-daemon/src/review_host.rs`). A **worker** (`mj-worker`, one per live session) is the data plane; it runs the AI coding harness, executes local Git capture and pre-push gate hooks (`mj-worker-review`), and receives rendered review verdicts from the daemon.

A **top-level session** is a user-created conversation with no entry in the `subagents` table. A **managed orchestrator** is a depth-1 worker sub-agent with `SubagentRecord { kind: Worker, orchestrator: true, handback_tool: true }` (`mj-core/src/subagent.rs:1016-1066`). Ordinary worker children borrow their parent's workspace and do not receive `mj-review` tools; workspace owners (top-level sessions and standalone orchestrators) receive the separate `mj-review` MCP server exposing `request_review`, `override_review`, and `set_baseline` (`mj-worker-mcp/src/subagent_mcp.rs:897-1045`).

A **worktree root** is the canonical repository directory path (`PathBuf`) returned by the worker's `CaptureDelta` (`RepoDelta.root`) and stored as keys in `PushFindingsRecord.trees` (`mj-core/src/storage.rs:588-599`).

The single actor loop inside `mj-review-host` (`HostState` in `mj-review-host/src/review_host/state.rs` and `dispatch.rs`) owns every session's `TurnReviewState` (`mj-core/src/storage.rs:407-430`), loaded lazily once per session via `when_loaded` (`dispatch.rs:74-85`), adopted in `HostState::adopt` (`state.rs:112-123`), composed in `HostState::compose` (`state.rs:128-151`), and persisted through an ordered FIFO persistence lane (`HostState::persist`, `state.rs:154-169`) to the `turn_review_state` table (`mj-store/src/database/turn_reviews.rs:84-115, 582-621`). Currently `TurnReviewState` stores `open_reviews`, `push_findings`, and `declined_findings`, and `mj-store/src/database.rs:34-37` is at `SCHEMA_VERSION = 174` with compatibility floor `MIRROR_SEAL_REVISION = 173`.

Review flows converge in `mj-review-host/src/review_host/`:
`begin.rs` and `reviewer.rs` prepare a push review by asking the worker for `CaptureDelta` (yielding authoritative `RepoDelta.root` paths) and resolving reviewer profiles; `persist.rs::prepared` (`65-76`) validates root conflicts and calls `open_review` before any reviewer child launches.
`resolve.rs::finish_push` and `deliver` record clean approvals, mutate `TurnReviewState`, compose one `MailboxEventBody::ReviewVerdict` per repository root in `verdict_events` (`324-347`), and commit mailbox insertion (`enqueue_verdict`) plus `close_review` together in `commit_delivery` (`408-437`).
`override_push.rs` and `operations.rs::ReserveOverride` (`194-205`) atomically resolve the target `PushFindingsRecord` (whose `trees` keys are the covered roots) before reserving, re-capturing the tree, writing an audit notice (`RecordNotice`), persisting `declined_findings`, and recording `refs/mj/overridden/<tree>`.
`set_base.rs` asks the worker to advance its review base to an already reviewed or overridden commit and sends `FinishBase { changed }` to `operations.rs:271-280`; when `changed == false`, state is untouched, and when `changed == true`, `advance_review_bases` clears declined findings for that root.

Every `MailboxEventBody::ReviewVerdict` is converted to `PlainText` on the daemon inside `prepare_review_or_report` (`mj-daemon/src/daemon/mailbox_delivery.rs:491-504`) via `render_mailbox_event` → `describe_mailbox_event` (`mj-core/src/mailbox.rs:531-574`), regardless of worker protocol version. Standing review and orchestrator instructions live in `mj-core/src/session_instructions.rs:189-213`, repository instructions live in `AGENTS.md:29-37`, and golden snapshots live in `mj-worker/tests/golden/`, `mj-core/tests/golden/mailbox-events.txt`, and `mj-review-host/tests/golden/asynchronous-review-results.txt`.

## Plan of Work

First (Milestone 1, standalone behavior-preserving commit), DRY all four genuine human-prompt surfaces into one canonical funnel `RuntimeState::submit_human_prompt` in `mj-daemon/src/daemon/state.rs` (and expose it on `ExportRuntime` in `mj-daemon/src/server_runtime/api.rs`). The helper takes `(handle, command_id, prompt, history_text: Option<String>, inherited_draft: Option<String>)` and executes the shared human-prompt sequence: write `mj_controller::database::record_user_prompt` when `history_text` is `Some` (logging on error), submit `RelayCommand::Prompt { prompt }` to `handle`, and clear any matching saved draft when `inherited_draft` is `Some`. Funnel the four human surfaces through it:
1. TUI chat prompts in `mj-daemon/src/daemon/terminal_operations.rs:41-86` (`terminal_submit_session_command`) when `command` is `RelayCommand::Prompt { prompt }` (leaving non-prompt `RelayCommand`s on `session.submit`).
2. TUI-queued startup prompts ONLY on the `StartupStep::Prompt` arm in `mj-daemon/src/daemon/state.rs:1791-1807`. Leave `StartupStep::ApiPrompt` (`state.rs:1821-1829`, child briefs) and `deliver_queued_session_message` (`state.rs:2064`, rendered peer `SessionMessage` fallback) on the raw non-human submission helper so they never enter `submit_human_prompt`.
3. Web and phone UI prompts in `mj-daemon/src/server_runtime/actions.rs:261-280` (`ControllerAction::Prompt`), delegating through `services.daemon_runtime.submit_human_prompt`.
4. HTTP `/prompt`, CLI `mj prompt`, and senderless `/message` in `mj-server/src/server/api/turns.rs:280-289` (`submit_prompt`): keep `backend.record_user_prompt(...)` before `held.release()` so a withdrawn prompt stays in prompt history without reaching submission, then call a new `backend.submit_human_prompt_with_id(...)` after `held.release()` succeeds which delegates to `self.exports.submit_human_prompt(..., history_text: None, None)` before `dismiss_startup_status`. Keep the legacy peer `SessionMessage` fallback in `mj-daemon/src/server_runtime/api/subagent_input.rs:367` on raw `prompt_with_id`.
Commit this behavior-preserving refactor on its own before starting the #1737 feature changes so any prompt-path regression is cleanly bisectable.

Second (Milestone 2), extend durable per-worktree review-chain storage without raising the schema compatibility floor. In `mj-core/src/storage.rs`, define `pub const REVIEW_CHECKIN_INTERVAL: u32 = 3;`, define `ReviewChainState { round: u32, checked_in_round: u32, last_counted_review_id: Option<String> }` with `#[serde(default)]` and `pub fn is_armed(&self) -> bool { self.round.saturating_sub(self.checked_in_round) >= REVIEW_CHECKIN_INTERVAL }`, and add `#[serde(default, skip_serializing_if = "BTreeMap::is_empty")] pub review_chains: BTreeMap<PathBuf, ReviewChainState>` to `TurnReviewState`. Update `TurnReviewState::advance_review_bases` to remove advanced roots from `review_chains`, and add small helpers on `TurnReviewState` to record a completed findings round (idempotent on `last_counted_review_id`), query armed roots for a slice of paths, and clear armed roots (`checked_in_round = round` only where `is_armed()` is true, returning `bool` indicating whether any root changed). In `mj-store/src/database.rs`, bump `SCHEMA_VERSION` from 174 to 175 while keeping `MIRROR_SEAL_REVISION = 173`. In `mj-store/src/database/schema.rs`, add compatible migration 175 (`ALTER TABLE turn_review_state ADD COLUMN review_chains TEXT`), following migration 174's pattern. In `mj-store/src/database/turn_reviews.rs`, add `review_chains` to the named SELECT in `turn_review_state_in` (`84-114`, defaulting empty on `NULL`) and to the explicit-column `INSERT ... ON CONFLICT(session_id) DO UPDATE` in `save_turn_review_state_with` (`582-621`, storing `NULL` when empty and JSON when non-empty). In `mj-review-host/src/review_host/state.rs:112-123` (`adopt`), explicitly copy `review_chains: loaded.review_chains.clone()` (`compose` clones `owner.part` automatically). Add one store test covering the migration loop through 175 plus an older-writer preservation check executing the old 10-column insert / 9-column conflict update and confirming `review_chains` survives untouched.

Third (Milestone 3), add verdict metadata, daemon-side target stamping, and STOP rendering with no relay protocol bump. In `mj-core/src/review/verdict.rs`, define `ReviewCheckinTarget { User, Parent }` (`#[serde(rename_all = "snake_case")]`) and add two optional fields to `ReviewPassEvidence`: `chain_round: Option<u32>` and `checkin: Option<ReviewCheckinTarget>` (both `#[serde(default, skip_serializing_if = "Option::is_none")]`). In `mj-daemon/src/review_host/controller_environment.rs:108-122` (`enqueue_verdict`), reuse the existing `load_subagent(session_id)` result: when the verdict is `ReviewVerdict::Findings { evidence, .. }` and `evidence.checkin.is_some()`, stamp `evidence.checkin = Some(if subagent.as_ref().is_some_and(|r| r.handback_tool) { ReviewCheckinTarget::Parent } else { ReviewCheckinTarget::User })` on a cloned event before `serde_json::to_string`. (Leave `MailboxEventBody::minimum_relay_protocol` and `RELAY_PROTOCOL_VERSION` unchanged because `prepare_review_or_report` already renders every `ReviewVerdict` to `PlainText` on the daemon for all workers.) In `mj-core/src/mailbox.rs:531-574` (`describe_mailbox_event`):
When `evidence.chain_round` is `Some(n)` on a completed `Findings` verdict, render `Review of commits {range} (round {n} since last clean review or set_baseline) found:` (defining the chain right in the header).
When `evidence.checkin` is `None`, retain the existing override/fix/re-review footer.
When `evidence.checkin` is `Some(ReviewCheckinTarget::User)`, drop the `"For each finding ... Fix the rest, commit, and call request_review again."` footer completely and replace it with a STOP block: state that round `{n}` has not converged, that repeated rounds signal a fragile design rather than isolated bugs, that `request_review` and `override_review` are paused for this worktree until the user replies, and that the agent must NOT patch further or start a redesign on its own—instead it must review the recurring findings across rounds, present the evidence and options to the user (even if it judges a design rethink is required), ask for approval, and end its turn (explicitly noting that an answer to a question tool does not resume reviews).
When `evidence.checkin` is `Some(ReviewCheckinTarget::Parent)`, replace that footer with the matching orchestrator STOP block: pause patching and redesigning, wait for or close any running workers, summarize the recurring findings, evidence, and proposed direction (even if a design rethink is warranted), and call `handback` to check in with its parent agent for approval (`request_review` and `override_review` resume once the parent replies).
Keep `Clean`, incomplete `Findings`, and `Failed` unchanged. Extend `mj-core/tests/golden/mailbox-events.txt` with round-header and both STOP cases.

Fourth (Milestone 4), wire the round-tracking and check-in gate state machine in `mj-review-host`, connect the two non-awaited daemon check-in calls, and update standing instructions.
In `mj-review-host/src/review_host/resolve.rs`:
In `deliver` (`170-253`), when `verdict.is_complete()` and `verdict` is `Findings`, call `owner.part.record_findings_round(&roots, &key.review_id)` (incrementing `round` and setting `last_counted_review_id` only for roots whose `last_counted_review_id != Some(review_id)`). Leave `DeliveryUndo` untouched: on a failed delivery, the increment stays, the retry sees the same `review_id` and does not double-count, and an interleaved check-in is never erased by rollback. On a clean verdict (`recorded == true`), `owner.part.advance_review_bases(&roots)` already removes those roots from `review_chains` without undo.
Update `verdict_events` (`324-347`) to annotate each per-root completed `Findings` event's `evidence.chain_round = Some(chain.round)` and `evidence.checkin = chain.is_armed().then_some(ReviewCheckinTarget::User)` (the daemon's `ControllerEnvironment::enqueue_verdict` overwrites `Some(_)` with `Parent` when `record.handback_tool` is true). Leave incomplete `Findings` and `Failed` unannotated (`None`).
In `mj-review-host/src/review_host/persist.rs::prepared` (`65-76`), right after extracting `roots` from `captured` and before `open_review` launches any reviewer child, check `owner.part.armed_roots(&roots)`. If non-empty, refuse via `StartRefusal` with a role-neutral message naming each blocked root and round count and instructing the agent to follow the round-N verdict (report to the user and end its turn—an answer to a question tool does not resume reviews—or hand back to its parent if it is a sub-agent). Leave `run_review_off` (`begin.rs`) ungated.
In `mj-review-host/src/review_host/operations.rs` (`ReserveOverride`, `194-205`), right after selecting the matching `PushFindingsRecord` and BEFORE inserting the reservation (so no reservation, `CaptureDelta`, `RecordNotice`, or `RecordOverridden` runs on refusal), check `owner.part.armed_roots` over `record.trees.keys()` and return the same role-neutral `StartRefusal` if any root is armed.
Verify `operations.rs::FinishBase` (`271-280`): when `changed == false`, it returns early preserving `review_chains`; when `changed == true`, `advance_review_bases` resets that root's chain.
In `mj-review-host/src/review_host/{host.rs,events.rs,dispatch.rs,state.rs}`:
Add `HostEvent::RecordSupervisorCheckin { session_id: String }` (no reply channel) and synchronous, non-awaited `TurnReviewHost::record_supervisor_checkin(&self, session_id: &str)` which calls `let _ = self.events.send(HostEvent::RecordSupervisorCheckin { session_id: session_id.to_owned() });`.
In `dispatch.rs`: queue `RecordSupervisorCheckin` in `deferred_admissions` while `!self.startup_ready`, route it through `when_loaded`, add explicit log-and-drop arms in both `startup_failure` handlers (`dispatch.rs:28-54` and `dispatch.rs:407-434`), and add an explicit log-and-drop arm in `state.rs::refuse` (used on `session_loaded` error at `state.rs:285-288`).
When handling a loaded `RecordSupervisorCheckin`, call `owner.part.record_supervisor_checkin()` (setting `checked_in_round = round` on armed roots only); if it returned `true`, call `self.persist(&session_id, None)` (ordinary FIFO save, logging on error); if `false`, do nothing (zero DB writes for unarmed or unknown sessions). Do NOT skip `leaving_row` roots.

Connect the two non-awaited daemon check-in calls at first acceptance:
1. Inside `RuntimeState::submit_human_prompt` (`mj-daemon/src/daemon/state.rs`), read `prior_ordinal` from `handle.view().snapshot.as_ref().map_or(0, |s| s.materialized.applied_event_ordinal)` before `handle.submit(...)`, and call `self.review_host().record_supervisor_checkin(&session_id)` only after `handle.submit(...)` succeeds with `ordinal > prior_ordinal` (excluding failed submissions and deduplicated retries of already-accepted command IDs).
2. Inside `mj-daemon/src/server_runtime/api/subagent_input.rs` (`deliver_subagent_input` / `enqueue_parent_message`), call `self.exports.record_supervisor_checkin(child)` in `enqueue_parent_message` only when `enqueued.inserted()` (`Enqueued::Inserted`, excluding `AlreadyQueued` replays, `TargetGone`, `Failed`, and validation/DB errors), and on the legacy turn route only after `handle.submit(...)` succeeds with `ordinal > prior_ordinal` (after existing `prompt_acceptance` replay checks).

Update standing instructions and goldens:
In `AGENTS.md:33-36`, replace *"After two or three review rounds when only P2 edge cases remain ... override the remaining P2s as tracked follow-ups"* with the settled policy: fixing legitimate P2 bugs against a sound design is good and you never override real bugs to save a round; three consecutive non-clean rounds trigger a design-fragility check-in gate pausing `request_review` and `override_review` until the user (top-level) or parent via `handback` (orchestrator) approves how to proceed—even when you already think a redesign is needed.
In `mj-core/src/session_instructions.rs:190` (`REVIEW_SERVER_INSTRUCTIONS`) and `208-213` (`ORCHESTRATOR_INSTRUCTIONS`), remove *"whether you are getting distracted by corner cases that can be simplified away"*, state that fixing real P2 bugs on a sound design is expected, explain the round-3 check-in gate (report evidence and end turn for top-level sessions—not via a question tool—or `handback` for orchestrators, even if a design rethink is needed), and remind agents to call `set_baseline` after pushing overridden work so the review chain starts fresh on the next task. Update affected instruction golden files (`mj-worker/tests/golden/session-instructions-parent.txt` and any others containing `REVIEW_SERVER_INSTRUCTIONS`).

## Milestones

Milestone 1 (Commit 1) isolates the `RuntimeState::submit_human_prompt` DRY refactor with zero behavior change. All four human-prompt paths share one method while `StartupStep::ApiPrompt` and peer `SessionMessage` remain separate. Verify with focused `mj-server` and `mj-daemon` prompt/startup tests and commit before touching review code.

Milestone 2 adds per-worktree `ReviewChainState` to `TurnReviewState`, migrates SQLite to revision 175 (compatible, floor 173), updates `turn_reviews.rs` and `HostState::adopt`, and adds one store test covering the all-revision migration loop plus older-writer column preservation. Verify with focused `mj-core` and `mj-store` tests.

Milestone 3 adds `ReviewCheckinTarget` and optional `chain_round`/`checkin` fields to `ReviewPassEvidence`, stamps `Parent` vs `User` inside `ControllerEnvironment::enqueue_verdict` from `record.handback_tool`, updates `describe_mailbox_event` with round headers and both STOP blocks, and extends `mj-core/tests/golden/mailbox-events.txt`. Verify with `mj-core` mailbox golden tests.

Milestone 4 implements the review-host round counter, `request_review` and `override_review` gating, clean/`set_baseline` resets, non-awaited `RecordSupervisorCheckin`, the two daemon check-in hooks (`submit_human_prompt` and `deliver_to_own_child`), and standing instruction/golden updates. Extend `mj-review-host/tests/golden/asynchronous-review-results.txt` for a three-round chain with refusal and release, plus focused tests for the tricky invariants (retried delivery counts once, gate survives host restart and releases, peer message and child brief do not release, parent message does). Verify with focused tests in `mj-review-host`, `mj-daemon`, `mj-worker`, and `mj-worker-staging`.

Milestone 5 runs per-crate Clippy and focused test suites on touched crates, commits the feature changes on `master`, runs `request_review`, resolves any findings, and pushes to `origin/master`.

## Concrete Steps

All commands run from `/home/jonathan/Projects/mjolnir/.mj/clones/5097370baf70502c45a9d18572f2be44` using `mbx` (`mbx test`, `mbx clippy`, `mbx fmt`).

Milestone 1 (preparatory DRY commit — done at `9b9ca73a7`):

    mbx test -p brokk-mj-server prompt
    mbx test -p brokk-mj-daemon server_runtime::tests::
    mbx test -p brokk-mj-daemon startup_prompt

Milestone 2:

    mbx test -p brokk-mj-core storage::
    mbx test -p brokk-mj-store schema::
    mbx test -p brokk-mj-store turn_reviews::

Milestone 3:

    mbx test -p brokk-mj-core mailbox::

Milestone 4:

    mbx test -p brokk-mj-review-host review_host::
    mbx test -p brokk-mj-daemon server_runtime::api::
    mbx test -p brokk-mj-worker session_instructions
    mbx test -p brokk-mj-worker-staging

Milestone 5 (final checks on touched crates before commit):

    mbx fmt --all -- --check
    mbx clippy -p brokk-mj-core -p brokk-mj-store -p brokk-mj-review-host -p brokk-mj-server -p brokk-mj-daemon -p brokk-mj-worker --all-targets -- -D warnings

Verify every filter executes a non-zero test count (zero-match filters report `ok` vacuously).

## Validation and Acceptance

Following the repository's testing guidelines, validation centers on extending the existing goldens plus targeted tests for the tricky conditions:

1. **Mailbox verdict golden (`mj-core/tests/golden/mailbox-events.txt`):** Extend with completed findings carrying `chain_round` (normal footer), `User` STOP block (no autopilot footer, explicitly noting question-tool answers do not resume reviews), and `Parent` STOP block (instructing `handback`).

2. **Asynchronous review-host golden (`mj-review-host/tests/golden/asynchronous-review-results.txt`):** Extend with a three-round chain proving rounds 1 and 2 deliver numbered verdicts, round 3 arms the gate and emits STOP, subsequent `request_review` and `override_review` refuse before reviewer launch/capture/notice, and `record_supervisor_checkin` unlocks both tools (with round 6 re-arming).

3. **Store migration and compatibility (`mj-store`):** Extend the all-revision migration loop to 175 (keeping floor 173) and add an older-writer preservation test proving the old 10-column insert / 9-column `ON CONFLICT DO UPDATE` leaves `review_chains` intact.

4. **Tricky invariants (targeted unit/integration tests):**
   - Retried verdict delivery counts a completed review round exactly once (`last_counted_review_id`) and does not double-count; `Failed` and incomplete verdicts do not increment; `Clean` and `set_baseline` (`changed == true`) reset while `changed == false` preserves; multi-root gating blocks only armed roots.
   - An armed gate persists across a `TurnReviewHost` restart, loads lazily via `when_loaded` (and `adopt`), and releases on the first `record_supervisor_checkin` afterward.
   - Peer `SessionMessage` (both mailbox and legacy fallback), withdrawn HTTP prompts, and `StartupStep::ApiPrompt` (child brief) do NOT release the gate; human prompts through `submit_human_prompt` and parent replies through `deliver_to_own_child` DO release it, and `ControllerEnvironment::enqueue_verdict` stamps `Parent` iff `record.handback_tool` is true.
   - Updated instruction goldens in `mj-worker/tests/golden/` (and `mj-worker-staging/tests/golden/` if affected) pass cleanly.

## Idempotence and Recovery

Migration 175 is strictly additive (`ALTER TABLE turn_review_state ADD COLUMN review_chains TEXT`) with compatibility floor unchanged at 173. Rolling back to a revision-173 or revision-174 daemon requires no data reset: older daemons ignore `review_chains` on read, preserve it on conflict update, and ignore optional `chain_round`/`checkin` keys inside stored `ReviewPassEvidence` JSON.

Failed verdict deliveries retain their counted `last_counted_review_id`, so retries never double-count and never clobber an interleaved check-in. Non-awaited check-in saves only write when an armed root actually changed; if a crash loses an unflushed check-in write, the gate remains safely armed and the next user or parent reply clears it. All tests run against temporary isolated stores.

## Artifacts and Notes

Expected verdict excerpt on round 3 for a top-level session (indented example):

    Review of commits aaaaaaa..bbbbbbb in /workspace/app (round 3 since last clean review or set_baseline) found:
    Reviewer 1 (session reviewer-one)
    ...
    STOP — Round 3 of this review chain without a clean verdict. Repeated rounds usually signal a fragile design, not just isolated bugs. Further `request_review` and `override_review` calls for /workspace/app are paused until the user replies. Do not patch further or start a redesign on your own. Review the recurring findings across rounds, report the evidence and options to the user (even if you judge a design rethink is required), ask for approval on how to proceed, and end your turn with that report (an answer to a question tool does not resume reviews).
    Review finished; this is the final result. No reviewers are still running.

Expected verdict excerpt on round 3 for an orchestrator session (indented example):

    Review of commits aaaaaaa..bbbbbbb in /workspace/app (round 3 since last clean review or set_baseline) found:
    Reviewer 1 (session reviewer-one)
    ...
    STOP — Round 3 of this review chain without a clean verdict. Repeated rounds usually signal a fragile design, not just isolated bugs. Further `request_review` and `override_review` calls for /workspace/app are paused until your parent replies. Do not patch further or start a redesign on your own. Wait for or close any running workers, summarize the recurring findings, evidence, and recommendation (even if you judge a design rethink is required), and call `handback` to check in with your parent agent for approval.
    Review finished; this is the final result. No reviewers are still running.

## Interfaces and Dependencies

In `mj-core/src/storage.rs`, define:

    pub const REVIEW_CHECKIN_INTERVAL: u32 = 3;

    #[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
    #[serde(default)]
    pub struct ReviewChainState {
        pub round: u32,
        pub checked_in_round: u32,
        #[serde(skip_serializing_if = "Option::is_none")]
        pub last_counted_review_id: Option<String>,
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        pub last_counted_armed: bool,
    }

    impl ReviewChainState {
        #[must_use]
        pub const fn is_armed(&self) -> bool {
            self.round.saturating_sub(self.checked_in_round) >= REVIEW_CHECKIN_INTERVAL
        }
    }

And add to `TurnReviewState`:

    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub review_chains: BTreeMap<PathBuf, ReviewChainState>,

In `mj-core/src/review/verdict.rs`, define:

    #[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
    #[serde(rename_all = "snake_case")]
    pub enum ReviewCheckinTarget {
        User,
        Parent,
    }

And extend `ReviewPassEvidence`:

    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub chain_round: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub checkin: Option<ReviewCheckinTarget>,

In `mj-review-host/src/review_host/host.rs` and `events.rs`, add (synchronous, non-awaited):

    pub fn record_supervisor_checkin(&self, session_id: &str)

backed by:

    HostEvent::RecordSupervisorCheckin {
        session_id: String,
    }

In `mj-daemon/src/daemon/state.rs` (and exposed on `ExportRuntime` in `mj-daemon/src/server_runtime/api.rs`), define the single human-prompt funnel and non-awaited parent check-in hook:

    pub(crate) async fn submit_human_prompt(
        &self,
        handle: &mj_controller::session_manager::ManagedSessionHandle,
        command_id: String,
        prompt: Vec<ContentBlock>,
        history_text: Option<String>,
        inherited_draft: Option<String>,
    ) -> Result<u64>

    fn record_supervisor_checkin(&self, _session_id: &str) {}

In `mj-server/src/server/api/subagent_backend.rs` (implemented in `mj-daemon/src/server_runtime/api.rs`), add the human-prompt submission method used by `submit_prompt` after `held.release()` (keeping raw `prompt_with_id` separate for non-human legacy peer delivery):

    fn submit_human_prompt_with_id(
        &self,
        session_id: String,
        text: String,
        command_id: Option<String>,
    ) -> BoxFuture<'_, Result<u64>>;

---

Revision note (2026-12-04): Revised after MJ Advisor's consolidated review. Adopted all eleven corrections and simplifications: removed relay protocol 105 (daemon `prepare_review_or_report` already renders every `ReviewVerdict` to `PlainText`), replaced awaited `SaveAck`/rollback with a synchronous non-awaited `RecordSupervisorCheckin` send, dropped the `leaving_row` skip and `DeliveryUndo` changes, moved the parent hook to `deliver_to_own_child`, restricted startup-prompt funneling to `StartupStep::Prompt` only (confirmed its sole non-test producer is TUI `terminal_queue_startup_prompt`), simplified `ReviewChainState` to `round` + `checked_in_round` + `last_counted_review_id`, moved target stamping into `ControllerEnvironment::enqueue_verdict` using `record.handback_tool` with role-neutral refusal text, dropped the pre-77 special case, split `submit_human_prompt` into its own preparatory commit, corrected storage upsert/adopt details, trimmed the test plan to repo rules, and recorded Calls A–C for user confirmation.
