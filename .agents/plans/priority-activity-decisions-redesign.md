# Redesign Activity and Decisions Around Daemon-Owned Priority Projection and Subject Identity

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is maintained in accordance with `.agents/PLANS.md` from the repository root.


## Purpose / Big Picture

Making even a small product change to Mjolnir's Priority screen — its **Activity** tab (the chronological stream of notable agent events) and **Decisions** tab (the actionable inbox of items waiting on the human operator) — currently spirals into ten or more review rounds across Go, TypeScript, and Electron. The root cause is structural: the daemon ships five raw ingredients (streamed decision cards, worker notification stacks/forms, work-complete episodes, activity feed entries plus a side-car answers slice, and session ignore flags), and every surface (terminal dashboard, Web viewer, Electron desktop app, desktop OS alerts, and Web Push) independently reconstructs both tabs, assigns different keys to the same underlying event, and joins historical feed references onto live interactive widgets.

After this redesign, one pure daemon projection computes **Decisions** and **Activity** once with separate semantic revisions, while every item carries one opaque, subject-based identity that never changes when an asynchronous GLiDE classification arrives for a reply that already triggered Work Complete. Specifically, a user will observe the following behaviors end to end across terminal, Web, and Desktop:

1. When an agent finishes its work with a reply that GLiDE also classifies as an Answer, **both Decisions and Activity show one combined card** instead of two duplicates. Dismissing it from Decisions clears both reasons idempotently by subject; opening the session from Decisions clears only the Work Complete reminder while keeping the Answer until Dismiss.
2. When a late Answer classification arrives while the operator is typing in Quick Reply or after they clicked Skip on Work Complete, the card keeps its exact identity, DOM position, cursor selection, draft text, and Skip state instead of morphing, moving, remounting, or jumping to the top.
3. **Activity never has Dismiss, Ignore, or Skip**, and clicking Open Session from Activity only navigates without mutating Decisions. Live Work Complete rows in Activity retain Quick Reply and Suspend, sharing the same session-scoped follow-up draft as Decisions. `Dismiss failure` moves into Web's session card and conversation header menus (matching Desktop and terminal).
4. **Suspended, permanently closed, and archived sessions never appear in Decisions.** Real suspend, permanent close, and archive atomically discard open explicit decision cards, retire pending answers (including evicted and still-pending pre-suspend ratings) via a durable per-session watermark, and clear Work Complete — without triggering any automatic activity on resume. Moving a live session (`TemporaryStop`) preserves open Decisions, Answers, and open Work Complete intact. Every `Suspended` / Resume branch inside Decisions disappears.
5. Terminal, Web, Desktop, and AFK all display identical counts from the same daemon projection, fixing Desktop's current bug where Answers are omitted from `decisionInbox`.


## Progress

- [x] (2026-12-18 18:10Z) Audited conversation history (`b30f42b1`, `bb0bbe5c`, `ae47f72e`, `cfab94ca`, `67697fdb`) and mapped Go, Web, Desktop, Push, and AFK implementations.
- [x] (2026-12-18 18:25Z) Authored initial ExecPlan incorporating user decisions (keep Quick Reply and Suspend on live Activity completions, pin Work Complete preview reply once at episode open, discard all Decisions on suspend with no automatic resume behavior).
- [x] (2026-12-18 18:50Z) Completed adversarial review with two oracles and integrated all P1 and P2 fixes (durable discard watermark on `sessions`, single-writer `reviewHost` check-in reconciliation, real-suspend settlement parity with `retireSessionKeepS3InTx` while preserving Move, keeping `DecisionSessionVisible` intact for Disconnected/Parked/Checkpointing/Move while guaranteeing suspended-empty by construction, separate `DecisionsRevision` and `ActivityRevision`, pinned first-position Activity coalescing, idempotent subject-based Dismiss, per-session follow-up drafts, Desktop old-daemon notice, and deferring all-0..5 worker rating transport to a tracked issue).
- [x] (2026-12-18 22:56Z) Milestone 1: Atomic discard of Decisions on real suspend/close/archive (schema revision 216), retryable Move preservation, quiet Resume via `CompletionDiscarded`, DRYed background trackers, single-writer `reviewHost` check-in cleanup, and removal of `DecisionCard.Suspended` UI/publication paths (pushed as `0fc46e81ce`).
- [x] (2026-12-18 23:21Z) Milestone 2: Worker `LastReplyItemID` / `LastReplyItemOrdinal` / `LastReplyItemKnown` turn tracking (relay protocol 128), pinned `reply_id` on `session_work_complete` and `ActivityWorkComplete`, batched read-only `LastMaterializedTextAgentReplyIDs` fallback, and child-only episode isolation (pushed as `0f1260e7f2`).
- [x] (2026-12-19 03:45Z) Milestone 3: Pure `core.ProjectPriority` (`PriorityDecisions` + `PriorityActivity` with independent semantic revisions), golden matrix test suite, `PriorityReferences()` scope/authorization wiring, `POST /priority/action` idempotent subject endpoint + `ControllerActionPriorityAction`, single-owner `activity_dismissed_replies` tombstones, derived live form/failure status, and transport at `client.ProtocolVersion` 135 (pushed as `3ffc2d6c85`).
- [x] (2026-12-19 15:25Z) Milestone 4: Cut Web and Desktop over to `PriorityDecisions` / `PriorityActivity` (adding Web `Dismiss failure` in `SessionCard` and `ConversationHeader`, keeping live Activity Quick Reply + Suspend, fixing Desktop `decisionInbox` + `Send and Next` live failures, renaming the tab to Notifications with `es`/`fr`/`pt-BR` catalogs, unifying daemon runtime/Activity incarnation for `POST /api/v1/activity/read`, preserving Chromium focus and Skip FIFO, deleting ~4,650+ net legacy lines; pushed as `145b58a5b0`).
- [x] (2026-12-19 22:02Z) Milestone 5: Cut Go terminal dashboard (TUI) and CLI runner over to `PriorityDecisions` / `PriorityActivity`, renamed TUI Priority tab/copy to Notifications, unified capability predicates, async `/api/v1/priority/action` flights, 4-way draft scoping with idle editor retirement and exact draft-key failure recovery, uniform `CardIdentity` click revalidation, shared `resolveTranscriptMessage`, and deleted client-side Priority reconciliation/ranking/dedup (~455 net fewer production lines in `go/internal/tui`; pushed as `d3dbd11a1d`).
- [x] (2026-12-19 22:20Z) Milestone 6: Bumped `client.ProtocolVersion` to 136 (`PriorityOnlyProtocol`), retired the `ActivityFeed` wire field from `RuntimeProjection`/`RuntimeDelta`/`ViewerSnapshot`/`daemonfeed`/Web with zero aliases while keeping internal `store.ActivityState`, `activityOwner`, `PriorityReferences()`, pre-128 fallback, and `store.CardEntries` intact; aligned wire/code/MCP names (`PriorityNotifications`, `priority_notifications`, `open_in_notifications`, `notifications_revision`, `PriorityTabNotifications`, `Priority (Notifications)`); verified end-to-end pre-128 live-worker daemon handoff (`TestWorkCompletePre128LiveWorkerHandoff`) and evicted-Answer lazy message loading in Chromium (`dashboard-inbox-composer.spec.js`).


## Surprises & Discoveries

- Observation: `b30f42b1` ("Align Glide turn classification") checked 211 real retained Work Complete events across 14 live sessions and found zero cases where a different assistant reply or late text arrived before the next turn or user input.
  Evidence: Session `b30f42b1c21549c9e6956e75b784ab92`, message 2274.
- Observation: `SuspendSettlementTemporaryStop.CloseKind()` returns `CloseKindSuspend` (`go/internal/controller/controller_lifecycle.go:4716-4762`), so `close_kind` cannot distinguish a Move from a real user suspend. Instead, `retireSessionKeepS3InTx` already runs at the exact four real-suspend settle points (`go/internal/store/database_sessions.go:1668-1669,2889-2890,2944,2976`), guarded by `suspended && State == Stopped`.
  Evidence: Oracle 1 & 2 review of `database_sessions.go` and `controller_lifecycle.go`.
- Observation: `ActivityState` is cached in daemon memory and committed under a SQLite revision CAS (`go/internal/store/database_activity_frontier.go:315-375`). Directly editing `activity_feed_entries` JSON from a suspend transaction races with `activityOwner`, AND a `PendingRating` restored after resume (`go/internal/worker/relay_checkpoint_hold.go:276-312`) for a pre-suspend message (ordinal 10) can complete after resume with a newer `PublishedOrdinal`. A durable per-session watermark `sessions.decisions_discarded_through_ordinal` written inside the real-suspend/archive transaction solves both races atomically without creating a second writer to `ActivityState`.
  Evidence: Oracle 1 & 2 review of `daemon_activity_feed.go` and `relay_checkpoint_hold.go`.
- Observation: `reviewHost` (`go/internal/reviewhost/review_host_dispatch.go:304-460`) saves whole `TurnReviewState` from memory, so writing `turn_review_state` directly inside the store's suspend transaction creates a second writer that can resurrect a withdrawn `CheckinDecisionID`. Making `reviewHost` the sole writer (with load-time healing if `CheckinDecisionID` points to a non-open card, always retaining `CheckinTarget = Card` so `core/storage.go:748-789` cannot silently disarm an armed gate) eliminates the race completely.
  Evidence: Oracle 1 & 2 review of `review_host_dispatch.go` and `core/storage.go`.
- Observation: Restricting Decisions visibility to `record.State == Running` would hide cards during transient `Disconnected`, `Checkpointing`, `Parked` (parent owning child forms), and `Stopped`-during-Move states, causing Desktop OS alerts to double-fire and blocking valid mailbox replies during reconnects. Keeping `DecisionSessionVisible` intact and making suspended-empty true by construction (atomic discard + refusing `propose_decision` on non-moving `Stopped`/archived sessions) preserves every non-suspend state seamlessly.
  Evidence: Oracle 1 & 2 review of `core/decision.go:195-211`, `daemon_attention.go:1055`, and `desktop/src/app/attentionModel.ts:9-19`.
- Observation: `daemon_work_complete.go:224-242` currently resets `session_work_complete` for every non-active session, including `Stopped` during a Move. Keeping `open` rows untouched during active moves (`p.Moves.ContainsKey(id)`) while still resetting `armed` rows preserves open Work Complete across Move without fabricating false completions.
  Evidence: Oracle 1 & 2 review of `daemon_work_complete.go:224-242`.
- Observation: Moving a coalesced Activity row from seq 40 past 41 to seq 42 can cause a physical DOM move and blur a focused Quick Reply input in Chromium. Keeping the coalesced Activity row at its first position (`min(seq)`) while using `UnreadSeq = max(contributor seqs)` for unread counts and `read_through_seq` eliminates DOM movement completely.
  Evidence: Oracle 2 review item 14.
- Observation: Desktop runs its unit tests via `node --test test/*.test.ts` (`desktop/package.json:13`), not Vitest, and Desktop can connect to older remote daemons (`desktop/electron/connections.ts`). Showing a clear "update mj on this host" notice when a remote daemon lacks `Priority` avoids carrying thousands of lines of legacy client projection.
  Evidence: `desktop/package.json:13`, `desktop/electron/updates.ts:1-109`.
- Observation: Sending `importance < 3` ratings through the existing `NotificationStack` would leak low-importance items into attention, bell alerts, and Web Push and could wedge `advanceActivity` prefix pruning. Deferring all-score transport to a dedicated future design (tracked in a GitHub issue) keeps this redesign focused and safe.
  Evidence: Oracle 1 §7 and Oracle 2 item 16.
- Observation: Milestone 1 review rounds 1–3 exposed that every remaining bug lived where background pollers re-derived lifecycle outcomes instead of trusting the settle transaction: (a) Work Complete reconciliation needed a DB-owned `sessions.decisions_epoch` + `(FailureGeneration, DecisionsEpoch, State, Archived)` fence under SQLite's `IMMEDIATE` write lock so pre-suspend busy/idle snapshots cannot reopen work after quick resume or same-state archive/unarchive; (b) temporary Move stops (`SaveTemporaryClose`, `SaveLifecycleSession`, `SaveMoveSourceCut`) and migration 215 must baseline `armed` Work Complete while preserving `open` directly so the tracker stops polling Move JSON; and (c) `hasRecoverableMoveWith` only checked active startup recovery, missing retryable failed/cancelled Moves (`OffersRetry`, `HoldsSourceEnvironment`, `AwaitsWorkerReload`, pinned suspend generation, and legacy `!IsResolved`).
  Evidence: Milestone 1 review rounds 1–3 and blind oracle check-in (`dec_0c44a90ab07fa358cf2310652c8674ee`).
- Observation: In Milestone 2, `lastMaterializedAgentItemIn` currently qualifies non-text chunks (`type<>'text'`, e.g., images), `RelaySnapshot` and `Checkpoint` enforce strict JSON decoding + `relayDBParts` registration, and arming Work Complete overwrites `row.ReplyID` — so M2's fallback query must filter `type='text' AND trim(text)<>''` and child-only suppression must preserve/check the prior episode's pinned reply ID across `armed`.
  Evidence: Read-only M2–M3 recon (`m2-m3-recon.md`).


## Decision Log

- Decision: Keep Quick Reply and Suspend on live Work Complete and coalesced follow-up rows in Activity, while removing all Dismiss, Ignore, Skip, and Acknowledge-on-Open controls from Activity and adding `Dismiss failure` to Web `SessionCard` and `ConversationHeader`.
  Rationale: Explicitly chosen by the user. Rendering live Activity follow-ups with the exact same `FollowUpCard` and subject `ID` as Decisions eliminates live-widget joining (`activityDeck`) while keeping Quick Reply and Suspend live in Activity.
  Date/Author: 2026-12-18 / User + Orchestrator.

- Decision: Pin Work Complete's `reply_id` once at episode open time (never dynamically re-pairing to a different reply; refreshing text only if that same reply resumes) and persist `reply_id` on both `session_work_complete` and `ActivityWorkComplete` rows.
  Rationale: Explicitly approved by the user and backed by 0/211 observed preview changes in live episodes. Persisting `reply_id` on the Activity row ensures historical coalescing survives subsequent episodes and restarts.
  Date/Author: 2026-12-18 / User + Orchestrator (revised per Oracle 1 §3).

- Decision: Discard all open Decisions (explicit decision cards, review check-ins, pending/evicted/in-flight Answers, and Work Complete) on real suspend, permanent close, and archive with no automatic activity on resume; preserve open Decisions, Answers, and open Work Complete across `Move` (`TemporaryStop`). Enforce via (a) `DiscardSessionDecisionsInTx` beside `retireSessionKeepS3InTx` and archive setters, (b) `sessions.decisions_discarded_through_ordinal` watermark, (c) `proposeDecisionWithGate` refusal on non-moving `Stopped`/archived sessions, and (d) `reviewHost` remaining the sole writer of `turn_review_state` with load-time + event-serialized clearing of withdrawn `CheckinDecisionID` (always preserving `IsArmed` and `CheckinTarget = Card`).
  Rationale: Eliminates every suspend/resume/move/reviewHost concurrency race identified by both oracles while satisfying user decision 3 strictly.
  Date/Author: 2026-12-18 / User + Orchestrator (revised per Oracle 1 & 2).

- Decision: Keep `DecisionSessionVisible` unchanged for `Running`, `Disconnected`, `Checkpointing`, `Parked`, and actively moving sessions; delete `DecisionCard.Suspended` and all suspended-Decision Resume UI branches completely.
  Rationale: Avoids hiding or double-alerting live cards on transient worker reconnects or Moves while guaranteeing suspended sessions have zero open cards by construction.
  Date/Author: 2026-12-18 / Orchestrator (per Oracle 1 & 2).

- Decision: Split the daemon-owned Priority projection into two independently versioned immutable structs at the same runtime cursor — `PriorityDecisions` (`DecisionsRevision`) and `PriorityActivity` (`ActivityRevision`) — computed in `captureRuntime` and reused by pointer when semantically unchanged.
  Rationale: Ensures Ignore/Mute/Decision/Form changes always bump `DecisionsRevision` without resending up to 1,000 unchanged Activity rows, and unrelated runtime ticks bump neither.
  Date/Author: 2026-12-18 / Orchestrator (per Oracle 1 & 2).

- Decision: Make `POST /priority/action` `dismiss` idempotent by subject ID (clearing any pending Answer for `(session, reply_id)` and any open Work Complete pinned to `reply_id`, or closing `episode_id` for `turn:` items) without a complex `PriorityActionBinding` stale-refusal protocol; keep `acknowledge_work` scoped to `episode_id`, and reuse existing `SetSessionNotificationsIgnored` for Ignore/Undo. Keep the existing `workCompleteTracker` and `activityFeedTracker` separate during the cutover.
  Rationale: Because a newer reply always has a distinct subject ID, subject-scoped dismissal cannot accidentally clear a newer reply and is naturally idempotent across the two existing owners without risking a high-churn tracker fusion during the main cutover.
  Date/Author: 2026-12-18 / Orchestrator (per Oracle 2 items 11 & 12).

- Decision: Key follow-up Quick Reply drafts per target session (matching TUI and Web's existing `work_complete:${sessionId}` preservation) and keep a focused Activity Quick Reply editor mounted until blur/send if the live episode closes while typing; keep coalesced Activity rows at `min(seq)` with `UnreadSeq = max(seq)` and keep Web's grouped Decisions DOM layout.
  Rationale: Prevents half-typed drafts from stranding under dead reply keys and prevents physical DOM moves from blurring Chromium `<input>` focus.
  Date/Author: 2026-12-18 / Orchestrator (per Oracle 1 §6 & Oracle 2 items 13 & 14).

- Decision: Defer delivering `importance < 3` ratings from the worker to the daemon (for a future 0–5 slider) out of this plan into GitHub issue #2196 (`https://github.com/BrokkAi/mjolnir/issues/2196`).
  Rationale: Both oracles independently confirmed that pushing low-importance ratings into `NotificationStack` leaks into attention/bell/Web Push and risks wedging `advanceActivity` prefix pruning. Deferring keeps this refactor cleanly scoped to removing the Priority spaghetti.
  Date/Author: 2026-12-18 / Orchestrator (per Oracle 1 §7 & Oracle 2 item 16).

- Decision: In Milestone 1 Round-3 check-in (`dec_0c44a90ab07fa358cf2310652c8674ee`), preserve Decisions/Work Complete across all retryable Moves via single-owner core Move predicates while keeping `proposeDecisionWithGate` restricted to actively executing Moves, move temporary-stop Work Complete reset into the temporary-stop transactions + migration (removing Move polling from the Work Complete tracker), keep Resume quiet for late pre-suspend ratings (suppressing brand-new unread Activity rows and `NotificationCard` alerts while preserving already-recorded Activity history), and DRY the shared `runNotificationTracker` loop across Activity, Work Complete, and Alert pollers.
  Rationale: Explicitly chosen by the user (`1 + DRY the bg pollers in question`), closing both Round-3 findings, the Move-without-tracker-tick armed Work Complete hole, and duplicated background tracker boilerplate in one coherent commit.
  Date/Author: 2026-12-18 / User + Orchestrator.

- Decision: In Milestone 1 Round-5 check-in (`dec_0261640c900e91412b3ba087f92100fb`), delete `LateDiscardedCompletion` and use the single monotone `CompletionDiscarded` rule at both `daemon_attention.go` and `daemon_activity_feed.go` (keeping `ActivityMutedCards` for cutoff receipts and in-place refresh of already-recorded Activity history).
  Rationale: Explicitly chosen by the user (`delete_late_predicate`) after both blind oracles independently converged on removing the interval-ordinal predicate, closing post-resume named-message revisions, two-suspend watermark reversal, and `Closing`-window ratings by construction.
  Date/Author: 2026-12-18 / User + Orchestrator.

- Decision: In Milestone 4 Round-3 (`dec_0fd1f97730562ceb6579db650ddd16da`) and Round-5 (`dec_0f92f4eadbe33e852f81e4a03b7be6b8`) check-ins, use each in-flight `PendingPriorityAction` object as its own ownership token across both success and error paths, extract one shared `acknowledgeWorkOnOpen` toast helper, delete duplicate `replyDrafts['priority_action:*']` state from `FollowUpCard`, show the Decision `"Loading decision…"` skeleton only when a card body is absent from `decisionCards` (never unmounting already-held immutable cards on global `decisionCardsCursor` changes), and keep `skippedPriorityIds: string[]` as an ephemeral tab-local FIFO cleared on sign-out (no feed-membership pruning).
  Rationale: Explicitly chosen by the user (`single_owner_token_and_toast` and `delete_both_guards`), eliminating duplicate pending owners, preventing unrelated card updates from dropping input focus, and preventing scoped feed omissions from losing Skip rank while deleting code.
  Date/Author: 2026-12-19 / User + Orchestrator.

- Decision: In Milestone 4 Round-7 (`dec_223d5eaf86f317d9c1c1ef802b9dfe3a`) and Round-9 (`dec_23a74529210225468c90d378ef99146f`) check-ins, keep Web `attentionCount` scoped to `PriorityDecisions` plus live launch failures (while live failed/unreachable sessions drive startup routing via `hasStartupAttention` and Desktop `Send and Next` via a single shared `isLiveFailureSession` predicate), keep follow-up Quick Reply drafts keyed per target session (`follow_up:<targetSessionId>`, tracking optional single-editor-per-session-group UX in #2203), and track pre-existing Web shell implicit-route and muted-launch-visibility edge cases in #2201 and #2202.
  Rationale: Explicitly chosen by the user (`fix_lazy_override_preexisting` and `fix_send_next_keep_per_session_draft`), preserving per-session draft continuity (`4c8cb850cb`) and Go TUI parity while keeping Decisions badge counts clean and deduplicating live-failure eligibility into one owner.
  Date/Author: 2026-12-19 / User + Orchestrator.

- Decision: Rename the Priority **Decisions** tab and user-facing inbox copy to **Notifications** across Web, Desktop, Go TUI, and MCP (`Notifications (%d)`, `No notifications waiting`, `Open in Notifications`, `Show answers and work completions in Notifications`, `Notification navigation`, `%d notification(s)`, `Priority (Notifications)`), and align the new `PriorityDecisions` / `priority_decisions` / `open_in_decisions` wire and code names to `PriorityNotifications` / `priority_notifications` / `open_in_notifications` at protocol 136 in Milestone 6 — keeping explicit `propose_decision` cards called **Decision** / `DecisionCard` and leaving stored SQLite schema names unchanged.
  Rationale: Directly requested by the user ("Also rename decisions to notifications") since the actionable Priority tab now holds decisions, questions, answers, and work completions together. Landing Web/Desktop UI copy in Milestone 4, TUI UI copy directly in Milestone 5, and the protocol-136 wire/symbol alignment + MCP text in Milestone 6 avoids protocol mismatch or double golden churn.
  Date/Author: 2026-12-19 / User + Orchestrator.

- Decision: In Milestone 4 Round-11 check-in (`dec_7961f6acb0aa47cc142523d9e30a7ef0`), unify the daemon's `runtimeHistory.incarnation` and `activityOwner.incarnation` into one shared immutable token initialized once before publishing (`initActivity`), and establish the 4-way Priority draft-scope rule: explicit decisions by `decision_id`, structured elicitations by `(holder, request_id)`, native input requests by occurrence-scoped `item.id`, and Answer/Work Complete follow-ups by target session (`follow_up:<targetSessionId>`, #2203). Track pre-existing in-tab sign-out `useUiStore` draft cleanup in #2204.
  Rationale: Explicitly chosen by the user (`fix_p1_incarnation_and_native_draft`) after Oracle 1 discovered that separate `activity-...` and `runtime-feed-...` incarnations broke production `POST /api/v1/activity/read` persistence for Web, Desktop, and Milestone 5 TUI, while occurrence-scoped `item.id` isolates native prompts without sacrificing follow-up draft continuity.
  Date/Author: 2026-12-19 / User + Orchestrator.

- Decision: In Milestone 5 Round-3 check-in (`dec_4b7e06560bb4cb27ad38fb15cec82937`), restore one uniform `entry.matches(&gesture.identity)` press-to-release validation across every Priority card button in `activateCardGesture` and delete five now-redundant fields from `NotificationGesture`.
  Rationale: Explicitly chosen by the user (`uniform_identity_check`) matching blind oracle guidance, closing the press-to-release Work Complete episode attachment race on Go to Session and every other button uniformly while deleting ~15 lines.
  Date/Author: 2026-12-19 / User + Orchestrator.


## Outcomes & Retrospective

All six milestones landed on `master`:
- **Single daemon owner**: `core.ProjectPriority` is now the sole producer of `PriorityNotifications` and `PriorityActivity` with independent semantic revisions (`NotificationsRevision` / `ActivityRevision`), subject-based IDs (`reply:`, `turn:`, `decision:`, `response:`, `elicitation:`, `native:`, `form:`, `failure:`, `launch:`), single-owner `activity_dismissed_replies` tombstones (schema rev 217), and idempotent `/api/v1/priority/action` handling at `client.ProtocolVersion` 136 (`PriorityOnlyProtocol`).
- **Atomic suspend discard & Move preservation**: Real suspend, permanent close, and archive atomically clear all open Decisions, Answers (via `sessions.decisions_discarded_through_ordinal` and monotone `CompletionDiscarded`), and Work Complete episodes (schema rev 216; closes #2197) while retryable Moves preserve them intact and `DecisionCard.Suspended` is gone across Go, Web, and Desktop.
- **Pinned Work Complete replies & pre-128 upgrade safety**: Relay protocol 128 (`RelayLastReplyIDProtocol`) pins `reply_id` once at episode open with child-only isolation; pre-128 live workers survive daemon handoff and resolve replies via `LastMaterializedTextAgentReplyIDs` (`TestWorkCompletePre128LiveWorkerHandoff`).
- **Thin DRY clients & Notifications rename**: Web, Desktop, and Go TUI all render `PriorityNotifications` and `PriorityActivity` directly with consistent **Notifications** labeling, `es`/`fr`/`pt-BR` catalogs, and zero `ActivityFeed` wire field or wire aliases (~4,650+ net lines removed in Web/Desktop and ~455 net production lines removed in `go/internal/tui`).
- **Retrospective lessons**: Every review-chain flare-up came from either dual writers (resolved by single-owner tombstones, unified daemon incarnation, and `reviewHost` sole ownership) or narrowing a uniform invariant during migration (resolved by restoring single-owner action tokens, uniform `CardIdentity` press validation, and exact draft-key recovery). Blind oracle consultations consistently found simpler, subtractive fixes and caught a real production P1 (incarnation split breaking Activity read persistence) before merge.
- **Tracked follow-up issues**: #2196 (0–5 rating transport), #2199, #2201 (implicit empty-URL route switching), #2202 (muted launch-failure count vs visibility), #2203 (single Quick Reply box per session group), #2204 (in-tab sign-out `useUiStore` draft cleanup), #2206 (Dismiss/Ignore guard during Quick Reply send + off-card send failure toast).


## Context and Orientation

Mjolnir is a Go control-plane daemon (`go/cmd/mj`, packages under `go/internal/`) supervising per-session data-plane workers (`go/cmd/mj-worker`), with three human interfaces: a terminal dashboard (`go/internal/tui/`), a React/TypeScript Web viewer embedded in the daemon (`web/`, built into `go/internal/server/data/web/dist`), and an Electron Desktop shell (`desktop/`) that bundles its own renderer importing `web/src` and adds native OS notifications, tray badges, and an AFK overlay.

Definitions of key terms used throughout this plan:

- **Daemon**: The control-plane process (`go/internal/daemon/`) owning SQLite (`go/internal/store/`), session lifecycle (`go/internal/controller/`), HTTP/SSE/WebSocket APIs (`go/internal/server/`), and review orchestration (`go/internal/reviewhost/`).
- **Worker**: A per-session process (`go/internal/worker/`) running the AI coding harness. Workers survive daemon restarts via a durable SQLite relay journal (`RelaySnapshot` in `go/internal/core/relay_snapshot.go`).
- **Priority**: The attention screen with two tabs: **Activity** (a 1,000-entry chronological stream of notable events with a single durable global read frontier `activity_read_through_seq`) and **Decisions** (the actionable inbox of items currently waiting on the person).
- **Decision Card (`propose_decision`)**: An explicit structured prompt stored in `decision_cards` (`go/internal/store/database_decisions.go`). A **review check-in** (`kind = 'review_checkin'`) is bound to a paused pre-push review gate in `turn_review_state` (`go/internal/store/database_turn_reviews.go`, owned solely by `reviewHost`); it cannot be dismissed and bypasses session mute.
- **Elicitation / Native Form**: An interactive form or native harness input prompt held by a worker (the **holder**, possibly a child subagent routed up to its first unmuted ancestor, the **display session**).
- **GLiDE Answer**: An assistant message classified asynchronously by the worker (`go/internal/core/relay_message_rating.go`) as answering a user question (`relevance.answer == true`). Answers appear in both Activity and Decisions until dismissed from Decisions (or retired by suspend discard); Activity history retains them until FIFO eviction.
- **Work Complete**: A daemon-owned milestone in `session_work_complete` (`go/internal/store/database_work_complete.go`, `go/internal/daemon/daemon_work_complete.go`) opened when a running top-level session and all of its descendants transition from busy to idle without a blocking decision, form, or failure.
- **Mute (`sessions.notifications_ignored`)**: Hides a session from both Activity and Decisions (except `review_checkin` cards).
- **Ignore (`sessions.work_complete_ignored`)**: Hides a session's Answers and Work Complete cards from Decisions only, leaving Activity and explicit decisions/forms visible.
- **Skip**: A purely client-local ordered deferral list in Decisions (re-skipping moves the item to the tail of deferred items so skipping everything never stalls).
- **RatingItem / StableID**: When a worker with turn classification enabled journals an assistant text chunk, `MessageRatingItem` (`go/internal/core/relay_message_rating.go:31`) assigns `"agent:" + providerID` (named) or `"agent:" + firstChunkOrdinal` (unnamed). Both `applyMessageRating` (`EntryMessageFound`) and transcript materialization (`go/internal/transcript/projection_session_update.go:461`) adopt that exact string.
- **Real suspend vs Move (`TemporaryStop`)**: User Suspend and Permanent Close settle through the four `retireSessionKeepS3InTx` paths (`database_sessions.go:1668,2889,2944,2976`) where `suspended && State == Stopped`. Moving a session (`SuspendSessionForMove`) uses `SuspendSettlementTemporaryStop` (`SaveTemporaryClose` / `SaveLifecycleSession`), which may briefly persist `State == Stopped` with `CloseKindSuspend` while an active recoverable row exists in `session_moves`.

Key repository paths:

- Core & wire types: `go/internal/core/` (`activity_feed.go`, `attention.go`, `decision.go`, `relay.go`, `relay_message_rating.go`, `relay_snapshot.go`, `relay_snapshot_assessment.go`, `relay_snapshot_commands.go`, `state.go`), `go/internal/wiretypes/runtime_feed.go`.
- Store & schema: `go/internal/store/` (`database.go` at schema version 214, `database_schema.go`, `database_decisions.go`, `database_activity_frontier.go`, `database_work_complete.go`, `database_sessions.go`, `database_session_move.go`, `database_materialized.go`, `database_turn_reviews.go`, `web_push.go`).
- Daemon, controller, reviewhost, server, client: `go/internal/daemon/` (`daemon_feed.go`, `daemon_activity_feed.go`, `daemon_work_complete.go`, `daemon_attention.go`, `daemon_actions.go`, `daemon_decisions.go`, `daemon_close.go`, `server_runtime_publication.go`), `go/internal/controller/controller_lifecycle.go`, `go/internal/reviewhost/` (`review_host_host.go`, `review_host_dispatch.go`, `review_host_state.go`), `go/internal/server/` (`server_api_dashboard.go`, `server_viewer_feed.go`, `server_viewer_wire.go`, `server_handlers.go`), `go/internal/client/daemon.go` (at protocol version 134).
- Go TUI: `go/internal/tui/` (`priority.go`, `priority_view.go`, `priority_cards.go`, `notifications_pane.go`, `decision_cards.go`, `activity_feed.go`, `operator_away.go`, `actions.go`, `notify.go`).
- Web & Desktop: `web/src/api/` (`types.ts`, `client.ts`), `web/src/stores/` (`useSessionStore.ts`, `selectors.ts`, `activityFeed.ts`, `activitySinceViewed.ts`, `useUiStore.ts`), `web/src/features/notifications/` (`notificationsLogic.ts`, `NotificationsView.tsx`, `FollowUpCard.tsx`, `DecisionCardItem.tsx`, `NotificationItem.tsx`, `InlineElicitationCard.tsx`, `submitDecision.ts`), `web/src/features/dashboard/SessionCard.tsx`, `web/src/features/conversation/ConversationHeader.tsx`, `desktop/src/app/` (`decisionInbox.ts`, `useDecisionInbox.ts`, `Away.tsx`, `Chrome.tsx`, `Conversation.tsx`, `systemAttention.ts`, `attentionModel.ts`).


## Plan of Work

This plan is organized into six independently testable, reviewable, and pushable milestones. Each milestone leaves `master` green and shippable before the next starts.

### Milestone 1: Atomic Discard of Decisions on Suspend, Close, and Archive

Goal: Ensure that real suspend, permanent close, and archive atomically discard every open Decision obligation (explicit decision cards, review check-ins, pending/evicted/in-flight Answers, and Work Complete) with zero automatic activity on resume, while preserving Move (`TemporaryStop`) and transient `Disconnected`/`Checkpointing`/`Parked` states intact, and deleting `DecisionCard.Suspended` and every suspended-Decision UI branch.

Work in SQLite schema and store (`go/internal/store/`):
1. Add schema revision 215 (`priorityRedesignRevision = toolDetailPendingRevision + 1` in `go/internal/store/database.go`, compatible forward migration in `go/internal/store/database_schema.go`). Migration 215 runs idempotently to:
   - Add `decisions_discarded_through_ordinal INTEGER NOT NULL DEFAULT 0` to `sessions`.
   - Add `reply_id TEXT NOT NULL DEFAULT ''` to `session_work_complete` (added in the same migration so only one schema version bump is required across Milestones 1 and 2).
   - Perform one-time Go cleanup (never raw JSON SQL) for every session that is currently `archived = 1`, OR is `state = 'stopped'` AND does NOT have an active recoverable move in `session_moves` (using the existing move phase predicates from `database_session_move.go` / `core/state_session_move.go`): withdraw its open `decision_cards` (each with a distinct `nextDecisionChangeSeq` preserving `created_seq`), set `sessions.decisions_discarded_through_ordinal` to the maximum of `materialized_sessions.applied_event_ordinal` and the highest pending Answer `CompletedOrdinal` for that session in `activity_feed_entries`, and reset any `session_work_complete` row to baseline `dismissed/''`.
2. Add `DecisionsDiscardedThroughOrdinal uint64` to `core.SessionRecord` (`go/internal/core/state.go`) and wire it into `database_state_io.go` load/save helpers.
3. Add `DiscardSessionDecisionsInTx(tx *Transaction, sessionID string, nowMs int64) (withdrawn int, clearedCheckin bool, err error)` in `go/internal/store/database_decisions.go`. Inside the caller's `*store.Transaction`, it:
   - Withdraws all `status = 'open'` `decision_cards` for `sessionID`, issuing a distinct `nextDecisionChangeSeq` per withdrawn card while preserving `created_seq` (matching `withdrawReviewCheckinCardsWith:814-847`).
   - Advances `sessions.decisions_discarded_through_ordinal` to `max(current, coalesce(materialized_sessions.applied_event_ordinal, 0), max pending answer completed_ordinal for sessionID)`.
   - Resets any `session_work_complete` row for `sessionID` to baseline `state = 'dismissed', episode_id = '', reply_id = ''`.
   - Does NOT touch `turn_review_state` or `activity_feed_entries` (keeping `reviewHost` and `activityOwner` as sole writers of their respective tables).
   - Ensures `decisionCardsWriteRevision` is bumped after commit via the transaction commit path whenever `withdrawn > 0` (and wakes runtime publication in the daemon).
4. Call `DiscardSessionDecisionsInTx` right beside `retireSessionKeepS3InTx` at all four real-suspend settle sites in `go/internal/store/database_sessions.go` (`saveLifecycleSessionTo:1669` when `closeMove.suspended && State == Stopped`, `saveClosedSessionWith:2890` when `suspended && State == Stopped`, `saveSuspendedSessionWith:2944`, `SettleStoppedSuspend:2976`), and inside both archive setters (`setSessionArchivedTo:3336` when archiving, `SaveStartupCleanupOutcome:4014` archive branch). Do NOT call it in `SaveTemporaryClose` or `SaveLifecycleSession` (Move path).
5. In `go/internal/store/database_decisions.go:proposeDecisionWithGate`, refuse new proposals inside the same transaction when the session is `archived = 1`, or when `state = 'stopped'` and no active recoverable move exists in `session_moves` (closing the in-flight `propose_decision` race while still preserving matching completed-request idempotency retries).

Work in `reviewHost` (`go/internal/reviewhost/` and `go/internal/daemon/`):
6. Keep `reviewHost` as the sole writer of `turn_review_state`. Update `reviewHost` session load (`HostEventSessionLoaded`) and refusal/event handling so that if any armed chain's `CheckinDecisionID` references a card that is no longer `status == 'open'`, `reviewHost` sets `chain.CheckinDecisionID = nil` while explicitly retaining `chain.IsArmed() == true` and `chain.CheckinTarget = &core.ReviewCheckinTargetCard` (preventing `core/storage.go:748-789` from silently disarming the gate on a plain message). Add a serialized `HostEventSessionSuspended{SessionID}` sent after real suspend commits so in-memory `HostState` immediately clears any withdrawn `CheckinDecisionID` and persists via `reviewHost`'s own save queue. Because no automatic wakeup or re-proposal occurs on resume, the user kicks the session back off when they want and the agent sees the armed gate and proposes a fresh card on its next `request_review`.

Work in daemon Answer filtering & Move Work Complete preservation (`go/internal/daemon/`):
7. Update `pendingAnswer` and `reconcileActivity` in `go/internal/daemon/daemon_activity_feed.go` to check `record.DecisionsDiscardedThroughOrdinal`: any completion with `CompletedOrdinal <= record.DecisionsDiscardedThroughOrdinal` is immediately excluded from `ActivityFeed.Answers` and retired (`AnswerDismissed = true`) on the next `activityOwner` commit while retaining its Activity history entry intact. This atomically covers evicted Answers, quick suspend-then-resume before a tracker ticks, and pre-suspend `PendingRatings` whose GLiDE call completes after resume (since `CompletedOrdinal` is the message's pre-suspend first event ordinal).
8. Update `workCompleteTransitions` (`go/internal/daemon/daemon_work_complete.go:224-242`) so that while `p.Moves.ContainsKey(id)` is true, an existing `open` Work Complete row is preserved untouched (while `armed` rows still reset so a Move never fabricates a false Work Complete).

Remove `DecisionCard.Suspended` everywhere:
9. Keep `DecisionSessionVisible` (`core/decision.go:195-211`) unchanged (preserving Disconnected, Checkpointing, Parked, and Move!). Delete `core.DecisionCard.Suspended` and `store.VisibleDecisionCard.Suspended` and remove all suspended-Decision Resume branches across `daemon_feed.go:1047`, `store/database_decisions.go:790`, `store/web_push.go:517`, `tui/` (`decision_cards.go`, `priority_cards.go`, `actions.go`, `notify.go`), `web/` (`DecisionCardItem.tsx`, `NotificationsView.tsx`, `submitDecision.ts`, `InlineElicitationCard.tsx`, `types.ts` — rebuild embedded Web bundle!), and `desktop/` (`Conversation.tsx`, `attentionModel.ts`, `systemAttention.ts`). Update tests that explicitly asserted the old suspended-card behavior (`daemon_decisions_test.go`, `server_decisions_test.go`, `database_decisions_test.go`, `tui/decision_cards_test.go`, `web/src/features/notifications/__tests__/decisions.test.tsx`).

Result and proof: Real suspend (including suspend superseding a Move, `SettleStoppedSuspend`, and archive) atomically clears explicit cards, review check-ins, pending/evicted/late-finishing Answers, and Work Complete; resuming leaves Decisions empty and review gates armed with no automatic prompt; Move preserves open cards, Answers, and open Work Complete; `DecisionCard.Suspended` no longer exists.

### Milestone 2: Pin `reply_id` on Work Complete and Persist Historical Copy

Goal: Give every reply-bearing Work Complete episode an exact, pinned `reply_id` matching `EntryMessageFound.Value` and transcript `StableID` (for both named and unnamed replies), persist it durably on both `session_work_complete` and `ActivityWorkComplete` events, and guarantee child-only follow-up cycles never borrow an earlier parent reply.

Work in Go worker and core (`go/internal/core/`, `go/internal/worker/`):
1. Bump `RelayProtocolVersion` from 127 to 128 (`RelayLastReplyIDProtocol`) in `go/internal/core/relay.go`.
2. Add three additive `omitempty` fields to `RelaySnapshot` and `RelayOperationalState` in `go/internal/core/relay_snapshot.go` (wiring `OperationalState()`, `worker/relay_db_diff.go`, checkpoint hold/restore in `worker/relay_checkpoint_hold.go`, and journal replay):
   - `LastReplyItemID string` — the `RatingItem` ID (`agent:<provider-id>` or `agent:<first-chunk-ordinal>`) of the final non-blank assistant text message in the current/latest turn, or `""` if none.
   - `LastReplyItemOrdinal uint64` — the event ordinal of that turn's completion or latest text chunk, allowing exact correlation against `CompletedOrdinal`.
   - `LastReplyItemKnown bool` — set `true` whenever the snapshot fold has observed a turn start or rated chunk under protocol 128+ with `RatingItem` enabled (distinguishing "known no text in this turn" from "pre-128 worker or Jev-disabled worker").
3. Reset `LastReplyItemID = ""` (and set `LastReplyItemKnown = true` when classification is enabled) at **every actual turn start** where the fold transitions `Execution = Running` (`go/internal/core/relay_snapshot_commands.go:295,485,837` covering user prompts, generated/mailbox/reminder/continuation prompts, and autonomous harness turns) and on `/clear` (`go/internal/core/relay_snapshot_assessment.go:577-594`). In `observeMessage` (`go/internal/core/relay_message_rating.go:54-72`), whenever a non-blank text chunk arrives with non-empty `RatingItem`, update `LastReplyItemID = id` and `LastReplyItemOrdinal = ordinal` (preserving across tool calls, ignoring image-only and blank chunks, and handling resumed named messages).

Work in store and daemon (`go/internal/store/`, `go/internal/daemon/`):
4. Persist `ReplyID` on `store.WorkCompleteRow` (`go/internal/store/database_work_complete.go`), `core.WorkCompleteNotice` (`go/internal/core/attention.go`), and `core.ActivityFeedEntry` (`go/internal/core/activity_feed.go` — populated on `ActivityWorkComplete` in `daemon_activity_feed.go:118-122` so historical Activity coalescing survives restarts and subsequent episodes!).
5. In `go/internal/daemon/daemon_work_complete.go`, enforce the exact pinning invariant when an episode transitions to `open`:
   - If the session's parent turn completed since the pre-episode armed baseline (`completedOrdinal > armedBaselineOrdinal`) AND `live.LastReplyItemKnown`: pin `row.ReplyID = live.LastReplyItemID` (which is `""` for text-less/tool-only turns), EXCEPT if the previous episode for this session already pinned the exact same `ReplyID` (in which case leave `ReplyID = ""` so a child-only cycle never borrows an earlier reply!).
   - If `completedOrdinal == armedBaselineOrdinal` (pure child-only busy->idle cycle with no new parent turn): always pin `row.ReplyID = ""` (`turn:` milestone).
   - For legacy pre-128 or Jev-disabled workers (`!LastReplyItemKnown`), pre-resolve `LastMaterializedTextAgentReplyID` **outside** the SQLite `IMMEDIATE` write transaction (using a read-only helper in `database_materialized.go` that skips both blank text and image-only items, respects `/clear`, and checks turn bounds matching `LoadMaterializedAgentItemThrough`) and pass the map of resolved fallback IDs into pure `workCompleteTransitions`.
   - Once an episode is `open`, its `ReplyID` is **pinned forever** for that episode (never overwritten while open; same-ID resumed text refreshes via transcript `LatestContentEventOrdinal` only).

Result and proof: Worker reducer tests cover named replies, unnamed replies, tool calls between text chunks, image-only trailing chunks, generated/mailbox tool-only turns, autonomous turns, `/clear`, and checkpoint save/restore; daemon tests verify child-only second cycles get empty `ReplyID` while parent+child first cycles pin the parent's `LastReplyItemID` and persist it onto both `session_work_complete` and `ActivityWorkComplete`.

### Milestone 3: Daemon-Owned `PriorityDecisions` & `PriorityActivity`, Golden Matrix Spec, and Idempotent `/priority/action`

Goal: Make the daemon the single owner of Decisions and Activity membership, coalescing, ordering, counts, AFK waiting list, and allowed actions — with independent semantic revisions for Decisions and Activity, a golden matrix test suite as the executable spec, and an idempotent subject-based `/priority/action` endpoint at `client.ProtocolVersion` 135 (`PriorityViewProtocol`).

Work in `go/internal/core/priority.go`:
1. Define `PriorityDecisions`, `PriorityActivity`, `PriorityItem`, `PriorityItemKind`, `PriorityReason`, `PriorityActions`, `PriorityMessageRef`, `PriorityFormRef`, `PriorityLaunchRef`, `PriorityActionRequest`, and the pure function `ProjectPriority(in PriorityProjectionInput) (PriorityDecisions, PriorityActivity)`.
2. Exact projection rules inside `ProjectPriority`:
   - **Canonical subject IDs**:
     - Assistant reply (`follow_up`): `reply:<session_id>:<reply_id>` (same ID for Work Complete only, Answer only, or Answer + Work Complete). Collapse any N duplicate feed rows sharing `(session_id, reply_id)` into one item so IDs never collide.
     - Text-less Work Complete (`follow_up`): `turn:<session_id>:<episode_id>`.
     - Explicit decision (`decision`): `decision:<decision_id>`.
     - Decision response receipt (`response`): `response:<decision_id>`.
     - Interactive form / native prompt (`elicitation` | `native` | `form`): canonical occurrence ID using quoted `(holder, native, normalized_request_id)` plus occurrence seq/raisedAtMs when reused, matching `daemon_activity_feed.go:54-69,179-207` (preserving holder routing and never turning review findings or inferred prose into requests).
     - Activity update (`update`): `reply:<session_id>:<reply_id>` when `MessageID` is known, else `update:<session_id>:<seq>`.
     - Failure (`failure`): `failure:<session_id>:<seq>`.
     - Browser launch failure (`launch`): `launch:<launch_id>`.
   - **Decisions rules**:
     - Excludes `Archived` sessions and non-moving `Stopped` sessions (preserving `Running`, `Disconnected`, `Checkpointing`, `Parked`, and active `Move` sessions, and all already-discarded suspended sessions have zero open items by construction from Milestone 1).
     - Explicit visible Decision Cards (`!NotificationsIgnored || IsReviewCheckin()`), live elicitations (`has_decision_form`), and live native prompts (`source == 'native'`) get `GroupTier = 0`.
     - Follow-ups (`!NotificationsIgnored && !WorkCompleteIgnored`): pending Answers (`!AnswerDismissed && CompletedOrdinal > DecisionsDiscardedThroughOrdinal`, including evicted Answers!) and eligible open Work Complete episodes (suppressed when the session has a visible `GroupTier == 0` item or failed/unreachable attention) get `GroupTier = 1`. Coalesce Answer + Work Complete whenever Work Complete has a non-empty `ReplyID` matching the Answer's `MessageID`.
     - **Actions in Decisions**:
       - `decision`: `Dismiss: !reviewCheckin, Skip: true, OpenSession: true`.
       - `elicitation`: `Skip: true, OpenSession: true` (`TargetSessionID = holder`).
       - `native`: `QuickReply: true, Skip: true, OpenSession: true` (`TargetSessionID = holder`).
       - `follow_up`: `QuickReply: true, Suspend: hasWorkComplete, Dismiss: true, IgnoreFollowUps: true, AckWorkOnOpen: hasWorkComplete, Skip: true, OpenSession: true`.
     - **Stable ordering**: Group by `SessionID`. Within a session, sort by `GroupTier` ascending, then stable subject timestamp (`CreatedAtMs`, using the earliest contributor timestamp when coalesced so late Answer arrival never shifts order!) descending, then `ID` ascending. Order session groups with `GroupTier == 0` groups before follow-up-only groups, then newest group timestamp descending, then `SessionID` ascending. Populate `DecisionsCount = len(Items)` and `WaitingSessionIDs` (unique `SessionID`s in group order).
   - **Activity rules**:
     - Built from retained FIFO entries in chronological `Seq` order.
     - **All Activity items have `Dismiss: false, IgnoreFollowUps: false, AckWorkOnOpen: false, Skip: false`.**
     - Coalescing in Activity: when retained `work_complete` (with non-empty `ReplyID`) and retained `completion` share `(SessionID, ReplyID)`, emit **one** Activity row placed at **`min(seq)` (first position)** so a live row never physically jumps in the DOM when a late Answer arrives, while setting **`UnreadSeq = max(seq)`** so reading an earlier seq 40 never clears a later Answer at seq 42, and reading seq 42 clears both!
     - Live Work Complete (standalone or coalesced with Answer, even if `WorkCompleteIgnored` hides it in Decisions, and even if the work-complete row was evicted while its matching retained completion still matches the live open episode): `Kind: "follow_up"`, `Historical: false`, `Actions: { QuickReply: true, Suspend: true, OpenSession: true }`.
     - Historical follow-up / standalone Answer / non-answer Update / Form / Response / Failure: `Historical: true` (or live form `Historical: false`), `Actions: { OpenSession: true }`.
     - Open or historical Decision in Activity: `Kind: "decision"`, `DecisionID`, `Headline`, `Actions: { OpenSession: true, OpenInDecisions: isCurrentlyOpenInDecisions }`.
     - Launch failure: `Kind: "launch"`, `Actions: {}` (stripped for terminal projections by `terminalPriorityActivity`, matching `terminalActivity`).
     - `UnreadCount`: count of non-launch Activity items with `UnreadSeq > ReadThroughSeq` (browser adds unseen launches locally, preserving existing `activityFeed.ts:158-163` behavior).
   - **Message selectors**: `PriorityMessageRef` sets **either** `MessageID` (when known) **or** `ThroughOrdinal` (only when `MessageID == ""`), NEVER both simultaneously, matching `server/server_handlers.go:567-576`. Carry `ContentRevision` (`LatestContentEventOrdinal` when available, else `MessageRevision`) so resumed message text refreshes cleanly.

Work in daemon capture, revisions, transport, and authorization (`go/internal/daemon/`, `go/internal/wiretypes/`, `go/internal/server/`, `go/internal/client/`):
3. Compute `PriorityDecisions` and `PriorityActivity` at the end of `captureRuntime` (`go/internal/daemon/daemon_feed.go`) after all inputs for the cursor (Records, Sessions, Verdicts, DecisionCards, ActivityState, WorkComplete, LaunchFailures, Attention) are captured. Compare semantically against the previous retained capture: reuse the previous pointer and revision if unchanged, otherwise assign the next monotonic revision within the daemon incarnation (`decisionsRev++` / `activityRev++`).
4. Add `PriorityDecisions *core.PriorityDecisions` and `PriorityActivity *core.PriorityActivity` to `wiretypes.RuntimeProjection`, `RuntimeDelta` (using pointer/revision equality and `terminalPriorityActivity` stripping launches for TUI), and `server.ViewerSnapshot` metadata (`server_viewer_wire.go`, `server_viewer_feed.go`). Keep `ActivityFeed` populated alongside `Priority*` during Milestones 3–5 so existing clients remain green until cut over.
5. Add `PriorityReferences(decisions, activity)` iterating all referenced sessions, holders, and message selectors; wire it into ALL THREE scope/authorization sites: `scopeSelectionBaseOf` (`wiretypes/runtime_feed.go:441`), `browserFeedScopeOf` (`server/server_viewer_wire.go:270`), and `notificationMessage` (`server/server_handlers.go:553`) — ensuring evicted pending Answers and pinned Work Complete `MessageID`s are authorized for lazy text reads!
6. Add `POST /priority/action` (`server_api_dashboard.go`, `daemon_priority_actions.go`, `client.DaemonClient.PriorityAction`, Web `ControllerAction` `{ action: "priority-action", priority_action: { session_id, item_id, action, episode_id? } }` — nested so there is no collision with the outer `action` field!):
   - `dismiss`: idempotent by subject `item_id`! For `reply:<session>:<reply_id>`, dismisses any pending Answer(s) matching `(session, reply_id)` in `activityOwner` AND dismisses any open `session_work_complete` episode whose pinned `reply_id == reply_id`. For `turn:<session>:<episode_id>`, dismisses only `episode_id`. Returns the resulting cursor/revision.
   - `acknowledge_work`: requires `episode_id` and clears only `session_work_complete` for that exact episode (leaving any paired Answer pending in Decisions).
   - Ignore/Undo continues using existing `SetSessionNotificationsIgnored` (single controller-backed writer!).
7. Bump `client.ProtocolVersion` from 134 to 135 (`PriorityViewProtocol` in `go/internal/client/daemon.go`).

Result and proof: `go/internal/core/priority_test.go` (golden matrix covering all arrival orders, coalescing, `min(seq)` position + `max(seq)` unread, evicted Answers, Ignore vs Mute, Suspend watermark, child-only cycles, and zero-Dismiss Activity) passes; `go/internal/daemon/daemon_priority_test.go` proves independent `DecisionsRevision` / `ActivityRevision` deltas (e.g., Ignore toggle updates Decisions without resending Activity, unrelated tick bumps neither), idempotent compound Dismiss, and `notificationMessage` authorization for pinned Work Complete and evicted Answers.

### Milestone 4: Cut Web and Desktop Over to `PriorityDecisions` and `PriorityActivity`

Goal: Replace Web and Desktop's client-side Priority projections, counts, and grouping with direct rendering of `meta.priority_decisions` and `meta.priority_activity`, add `Dismiss failure` to Web's session menus, fix Desktop's missing Answer count, and make Chromium Quick Reply focus/selection rock-solid.

Work in `web/` and `desktop/`:
1. **Types & Store (`web/src/api/types.ts`, `web/src/api/client.ts`, `web/src/stores/useSessionStore.ts`, `web/src/stores/useUiStore.ts`)**:
   - Mirror `PriorityDecisions`, `PriorityActivity`, `PriorityItem`, `PriorityActions`, and nested `ControllerAction` `"priority-action"`.
   - Ingest `meta.priority_decisions` and `meta.priority_activity` in `applySnapshot` and `applyFrame` deltas.
   - Replace `acceptedDismissals` and `acceptedWorkCompleteDismissals` caches with an in-flight `pendingPriorityActions` map keyed by `(item_id, action, episode_id)` cleared when the action settles and the response cursor/revision is observed.
   - Replace `skippedDecisionKeys` with `skippedPriorityIds: string[]` (opaque FIFO deferred IDs cleared on sign-out, with no feed-membership pruning so transient gaps, relabels, or scoped feed omissions never lose Skip order). Re-skipping an already-skipped item moves it to the tail of `skippedPriorityIds` (FIFO deferred queue, never stalling when all items are skipped).
   - Key follow-up Quick Reply drafts in `replyDrafts` **by target session ID** (`follow_up:<targetSessionId>`, preserving `4c8cb850cb` draft continuity across new replies and live->historical transitions while sharing drafts cleanly between Activity and Decisions!). Clear on send success only if the submitted command and draft edit generation still match. Keep `decisionDrafts` keyed by `decision_id` and elicitation drafts keyed by canonical `(holder, request_id)`.
2. **Priority UI (`web/src/features/notifications/`)**:
   - Refactor `NotificationsView.tsx` to render `meta.priority_decisions` (keeping the grouped session layout, partitioning ready vs deferred FIFO skips cleanly) and `meta.priority_activity` directly. If a `decision` item references a `decision_id` whose `DecisionCard` body is not yet in `decisionCards`, render an inert generic loading skeleton (open Decision items omit `headline`; the full card arrives on the card stream) without dropping drafts or unmounting already-held cards during unrelated card updates.
   - Refactor `FollowUpCard.tsx` to render a `PriorityItem` directly, driving every button strictly from `item.actions` (`quick_reply`, `suspend`, `dismiss`, `ignore_follow_ups`, `ack_work_on_open`, `open_session`, and `onSkip` when `item.actions.skip` is true). Render `<LazyMessage key={item.message.revision}>` as a sibling outside the Quick Reply `<form>`. If a live Activity `FollowUpCard` transitions to `Historical: true` while its `<input>` currently has focus, keep the Quick Reply editor mounted until blur or send (while removing obsolete `Suspend` immediately) so typing is never interrupted!
   - In Activity: render `decision` rows with headline, summary, **Open in Decisions** (jumping via `pendingDecisionId` with bare `decision_id` when `actions.open_in_decisions`), and **Go to Session** (no Dismiss, no embedded interactive `DecisionCardItem`). Use `failure_attention` on failure items to distinguish failed from unreachable, even without diagnostic text. Render historical follow-ups, updates, responses, forms, and failures cleanly with **Go to Session** only (zero Dismiss controls in Activity).
   - Delete `ActivityDecision`, `activityDeck`, `decisionSessionGroups`, `visibleWorkComplete`, legacy local Activity projection (`projectActivity`, `retainActivity`, `fallbackActivityId`, legacy branch of `activitySinceViewed.ts`), and duplicated `attentionCount` logic in `selectors.ts`. Keep `activityReader` thin: reads `meta.priority_activity.read_through_seq` / `entries` (marking the greatest actually rendered eligible `unread_seq` when visible & signed in, without waiting on `decisionCardsCursor`), plus local seen tracking for browser `launch` entries.
3. **Web `Dismiss failure` in Session Menus (`web/src/features/dashboard/SessionCard.tsx`, `web/src/features/conversation/ConversationHeader.tsx`)**:
   - Add `Dismiss failure` (gated on `failureDismissalTarget(session)`, matching Desktop's `SessionMenu.tsx:135`) to both `SessionCard` and `ConversationHeader`, with translations in `en`, `es`, `fr`, and `pt-BR`.
4. **Desktop (`desktop/src/app/`)**:
   - Cut `decisionInbox.ts` / `useDecisionInbox.ts`, `Chrome.tsx`, `Away.tsx`, and `Conversation.tsx` (`sendAndNext`) over to `meta.priority_decisions` and `meta.priority_activity` (fixing Desktop's missing Answer count automatically!).
   - If Desktop connects to an older remote daemon whose snapshot lacks `meta.priority_decisions`, show a clear notice in Priority naming the remote daemon to update (matching SSH's protocol mismatch guidance).
   - Keep `systemAttention.ts` / `attentionModel.ts` OS alert dedup identities (`decisionOfferControls` and session attention tuples) intact so upgrades never spam duplicate OS notifications. Keep `Conversation.tsx` inline open `DecisionCardItem` rendering (running/active sessions, including muted running sessions).
   - Rebuild the embedded web bundle (`cd web && npm run build`).

Result and proof: All Web Vitest tests, Desktop `node --test` tests, and Playwright E2E tests pass, including Chromium tests proving (a) combined Answer + Work Complete in Decisions and Activity with Quick Reply + Suspend in Activity and zero Dismiss in Activity, (b) Quick Reply DOM node identity, focus, and cursor selection survive when Answer arrives mid-typing (with an intervening Activity entry between them!) and when a live Activity row turns historical while focused, (c) Skip stays deferred across Answer arrival and cycles cleanly when all items are skipped, (d) `Dismiss failure` works from Web `SessionCard` and `ConversationHeader`, and (e) Desktop `decisionInbox` and `Away` include pending Answers.

### Milestone 5: Cut Go TUI Over to `PriorityDecisions` and `PriorityActivity`

Goal: Replace the TUI's duplicated Priority candidate scanning, Activity queuing, grouping, counting, and 5-variant `SkippedCard` machinery with thin rendering over `RuntimeProjection.PriorityDecisions` and `PriorityActivity`.

Work in `go/internal/tui/` and `go/internal/cli/`:
1. Ensure TUI runtime ingest (`go/internal/daemon/pollers_remote.go`, `go/internal/cli/dashboard_run.go`, `go/internal/cli/dashboard_drains.go`) delivers matched `PriorityDecisions`, `PriorityActivity`, and `DecisionCards` updates cleanly, rendering an inert generic loading skeleton if a deferred `DecisionCard` body is still streaming.
2. Replace `buildPriorityCandidates`, `entryIsDecision`, `showFollowUpsInDecisions`, `daemonActivityDeck`, client-side `reconcileActivity` / `activityDiscarded` / `viewedActivity`, and `pendingAnswers()` (`priority.go`, `notifications_pane.go`, `activity_feed.go`) with direct rendering of `RuntimeProjection.PriorityDecisions` and `PriorityActivity`.
3. Replace 5-variant `SkippedCard` (`notifications_pane.go:302-327`) with `skipped []skippedPriorityItem` (`{id, sessionID}`), moving re-skipped IDs to the tail (FIFO deferred order), partitioning ready vs deferred before reversing for the TUI's bottom-up presentation.
4. Drive `priorityTotals`, the waiting chip, and `operator_away.go:255-268` directly from `PriorityDecisions.DecisionsCount`, `PriorityActivity.UnreadCount`, and `PriorityDecisions.WaitingSessionIDs`.
5. Drive every button AND keyboard shortcut in `priority_cards.go` and `notifications_pane.go` strictly from `item.Actions` (`QuickReply`, `Suspend`, `Dismiss`, `IgnoreFollowUps`, `AckWorkOnOpen`, `Skip`, `OpenSession`, `OpenInDecisions`), routing follow-up Dismiss / AckWork to `DashboardActionPriorityAction` -> `POST /priority/action` (and Ignore to existing `SetSessionNotificationsIgnored`), while keeping follow-up Quick Reply drafts keyed per target session (`replies[targetSessionID]`).
6. Keep TUI's inline conversation decision pane (`drawSessionDecisions`, Ask + Steer, `decision_cards.go:984-1150`) intact for active sessions (including muted running sessions) and ensure transient Moves or cursor gaps do not prune decision drafts.
7. Keep `TakeDrawnActivity` advancing `POST /activity/read` using the greatest rendered `item.UnreadSeq` against `PriorityActivity.ReadThroughSeq` / `HighWaterSeq`.

Result and proof: Full `go/internal/tui` suite (including layout and snapshot tests) passes with ~1,500+ fewer lines of duplicated projection code; new TUI tests cover combined Answer + Work Complete cards, live Activity Quick Reply + Suspend with zero Dismiss and navigation-only Open Session, Skip FIFO across Answer arrival, and parity with Web/Desktop.

### Milestone 6: Retire Redundant `ActivityFeed` Wire Channel and Legacy Client Fallbacks

Goal: Clean up the dual wire fields introduced during the staged cutover and verify end-to-end upgrade/handoff safety with older live workers.

Work:
1. Bump `client.ProtocolVersion` to 136 (`PriorityOnlyProtocol`) and remove the now-unused `ActivityFeed` wire field from `RuntimeProjection`, `RuntimeDelta`, and `ViewerSnapshot` metadata (retaining `store.ActivityState` tables and `PriorityReferences()` as the sole lazy message and browser-scope authorization source).
2. Retain the single compact daemon ingress adapter (`daemon_attention.go` + pre-128 `LastMaterializedTextAgentReplyID` fallback) so older live workers (`protocol < 128`) keep running across daemon upgrades without restart or data loss, and keep `store.CardEntries` Web Push inputs intact.
3. Track future all-score worker delivery for the 0–5 importance slider in GitHub issue #2196 (filed at plan revision time).

Result and proof: Isolated daemon upgrade tests pass with an older live worker surviving handoff; browser tests verify lazy message loading for an Answer whose Activity row was evicted (with `ActivityFeed` removed); full Go, Web, Desktop, Playwright, lint, cross-platform vet, and localization suites pass cleanly.


## Concrete Steps

All Go commands run from the repository root (`/home/jonathan/Projects/mjolnir/.mj/clones/7c94adb1b540c449c0c8a788f1831451`). Use `go/scripts/go-dev` for fast tests and `go/scripts/build.sh` for runnable binaries.

Go package tests:

    go/scripts/go-dev test ./internal/core ./internal/store ./internal/daemon ./internal/reviewhost ./internal/controller ./internal/server ./internal/tui ./internal/wiretypes

Focused golden projection test (Milestone 3):

    go/scripts/go-dev test -v -run TestProjectPriority ./internal/core

Web unit tests, typecheck, and embedded viewer build:

    cd web && npm test -- --run
    cd web && npm run build

Desktop typecheck and unit tests (uses `node --test`, not Vitest):

    cd desktop && npm run typecheck && npm test

Playwright browser end-to-end tests:

    cd tests/e2e/web && npx playwright test

Cross-platform compile, vet, logfmt, and localization checks before push:

    go/scripts/build.sh
    cd go && GOOS=darwin go vet ./... && GOOS=windows go vet ./...
    go/scripts/go-dev test ./internal/logfmt ./internal/tui -run TestTranslation

Each milestone is committed on `master`, submitted via `request_review` in parallel with full validation suites, and pushed to `origin/master` once both review and validation pass.


## Validation and Acceptance

Acceptance is defined by observable user behavior verified by automated tests that fail before the change and pass after:

1. **Suspend, Close, Archive vs Move (Milestone 1)**:
   - Store + daemon + reviewHost tests verify that real suspend (`SaveSuspendedSession`, `SaveClosedSessionWithCloseKind`, `SettleSupersededMoveSourceWithCloseKind`, `SettleStoppedSuspend`) and archive (`setSessionArchivedTo`, `SaveStartupCleanupOutcome`) atomically withdraw open explicit and `review_checkin` cards, advance `decisions_discarded_through_ordinal`, reset `session_work_complete`, and leave `turn_review_state` armed with `CheckinDecisionID == nil` and `CheckinTarget = Card` even if `reviewHost` saves before the suspend hook runs or the daemon restarts mid-transition.
   - Verify a pre-suspend `PendingRating` that finishes after resume does NOT appear in Decisions, while a genuinely new post-resume Answer DOES appear.
   - Verify `propose_decision` arriving after suspend for a non-moving `Stopped` session is refused inside `proposeDecisionWithGate`.
   - Verify `SuspendSessionForMove` (`TemporaryStop`), including running migration 215 while a Move sits `Stopped`, preserves open Decision Cards, pending Answers, and open Work Complete intact.
2. **Pinned `reply_id` and child-only isolation (Milestone 2)**:
   - Worker reducer tests verify `LastReplyItemID` and `LastReplyItemKnown` across named replies, unnamed replies, tool calls between chunks, image-only trailing chunks, generated/mailbox tool-only turns, autonomous turns, `/clear`, and checkpoint save/restore.
   - Daemon tests verify a parent+child first idle cycle pins the parent's `reply_id` onto both `session_work_complete` and `ActivityWorkComplete`, while a subsequent child-only busy->idle cycle pins `""` (`turn:` identity) and never borrows the parent's earlier reply.
3. **Golden projection matrix and independent revisions (Milestone 3)**:
   - `TestProjectPriority` proves both arrival orders (Work Complete before Answer and Answer before Work Complete) produce one `reply:<session>:<reply_id>` item in both Decisions (same `ID` and `GroupTier`) and Activity (pinned at `min(seq)` with `UnreadSeq = max(seq)`), preserving evicted Answers in Decisions across restart, applying Ignore to Decisions only and Mute to both (except `review_checkin`), keeping Quick Reply + Suspend on live Activity Work Complete rows even when Ignore hides them in Decisions, and never putting Dismiss/Ignore/Skip/AckWorkOnOpen in Activity.
   - Capture/delta tests prove toggling Ignore or answering a card bumps `DecisionsRevision` without bumping `ActivityRevision` or resending Activity rows, and unrelated ticks bump neither.
   - Daemon action tests prove idempotent subject-based `dismiss` clears both Answer and pinned Work Complete without touching a newer reply, while `acknowledge_work` clears only the specified episode and leaves the paired Answer open.
4. **Web, Desktop, Chromium focus, and `Dismiss failure` (Milestone 4)**:
   - Playwright Chromium tests open Quick Reply on a live Work Complete card in Decisions and in Activity (with an intervening Activity entry between seq 40 and late Answer seq 42), type text, select a substring, deliver the late Answer classification, type the next character, and assert the `<input>` DOM node identity, selection replacement, and text survive uninterrupted — and also assert a focused live Activity Quick Reply editor survives the episode turning historical until blur.
   - Playwright tests verify Skip stays deferred across Answer arrival, re-skipping cycles cleanly when all items are skipped, `Dismiss failure` works from Web `SessionCard` and `ConversationHeader`, and Activity has zero Dismiss buttons.
   - Desktop `node --test` tests verify `decisionInbox`, `Away`, and `Chrome` badge include pending Answers, OS alert dedup identities do not double-fire, and an old remote daemon without `Priority` shows a clear update notice.
5. **TUI parity (Milestone 5)**:
   - Go TUI tests verify combined Answer + Work Complete cards, live Activity Quick Reply + Suspend without Dismiss, navigation-only Open Session in Activity, Skip FIFO across Answer arrival, inline conversation Ask/Steer on running/muted sessions, and matching counts with Web/Desktop.
6. **Clean cutover and upgrade safety (Milestone 6)**:
   - Isolated daemon upgrade tests verify an older live worker (`protocol < 128`) survives handoff cleanly with fallback `reply_id` resolution, and browser tests verify lazy message reads for an evicted pending Answer after `ActivityFeed` is removed from the wire.


## Idempotence and Recovery

- Schema revision 215 is forward-only and idempotent: both additive `ALTER TABLE` statements check existing columns first, and the one-time cleanup touches only non-moving `stopped` and `archived` sessions' currently open rows.
- Relay protocol 128 adds only `omitempty` JSON fields, so live pre-128 workers keep running across daemon upgrades without restart or data loss; the daemon ingress adapter resolves their fallback `reply_id` cleanly until they naturally restart at idle.
- Client-daemon protocol 135 (and 136 in Milestone 6) triggers automatic local daemon replacement in `ConnectOrStart`, Web is embedded in the daemon binary, and Desktop shows an explicit update notice against pre-`Priority` remote daemons.
- Each milestone is committed, reviewed, and pushed independently; earlier milestones remain complete and shippable if later work pauses.


## Artifacts and Notes

Reference commit baseline: `f4e1cae4aa` (`master`).
Oracle reviews integrated in Revision 2: adversarial audits from two independent xhigh oracles verifying concurrency boundaries in `database_sessions.go`, `database_activity_frontier.go`, `review_host_dispatch.go`, `daemon_work_complete.go`, `daemon_feed.go`, `wiretypes/runtime_feed.go`, `server_viewer_feed.go`, `desktop/electron/updates.ts`, and `web/src/features/notifications/`.


## Interfaces and Dependencies

In `go/internal/core/priority.go`, define the daemon-owned Priority projection types and pure projection function:

    type PriorityItemKind string

    const (
        PriorityKindDecision    PriorityItemKind = "decision"
        PriorityKindElicitation PriorityItemKind = "elicitation"
        PriorityKindNative      PriorityItemKind = "native"
        PriorityKindFollowUp    PriorityItemKind = "follow_up"
        PriorityKindUpdate      PriorityItemKind = "update"
        PriorityKindForm        PriorityItemKind = "form"
        PriorityKindResponse    PriorityItemKind = "response"
        PriorityKindFailure     PriorityItemKind = "failure"
        PriorityKindLaunch      PriorityItemKind = "launch"
    )

    type PriorityReason string

    const (
        PriorityReasonAnswer        PriorityReason = "answer"
        PriorityReasonWorkComplete  PriorityReason = "work_complete"
        PriorityReasonReviewCheckin PriorityReason = "review_checkin"
    )

    type PriorityActions struct {
        QuickReply      bool `json:"quick_reply,omitempty"`
        Suspend         bool `json:"suspend,omitempty"`
        Dismiss         bool `json:"dismiss,omitempty"`
        IgnoreFollowUps bool `json:"ignore_follow_ups,omitempty"`
        AckWorkOnOpen   bool `json:"ack_work_on_open,omitempty"`
        Skip            bool `json:"skip,omitempty"`
        OpenSession     bool `json:"open_session,omitempty"`
        OpenInDecisions bool `json:"open_in_decisions,omitempty"`
    }

    type PriorityMessageRef struct {
        MessageID      string `json:"message_id,omitempty"`
        ThroughOrdinal uint64 `json:"through_ordinal,omitempty"`
        Revision       uint64 `json:"revision,omitempty"`
    }

    type PriorityFormRef struct {
        Holder     string `json:"holder"`
        RequestID  string `json:"request_id"`
        RaisedAtMs int64  `json:"raised_at_ms"`
        Native     bool   `json:"native,omitempty"`
        Message    string `json:"message"`
    }

    type PriorityLaunchRef struct {
        LaunchID    string `json:"launch_id"`
        WorkspaceID string `json:"workspace_id,omitempty"`
        Error       string `json:"error,omitempty"`
    }

    type PriorityItem struct {
        ID              string                   `json:"id"`
        Seq             uint64                   `json:"seq,omitempty"`
        UnreadSeq       uint64                   `json:"unread_seq,omitempty"`
        SessionID       string                   `json:"session_id"`
        TargetSessionID string                   `json:"target_session_id,omitempty"`
        Kind            PriorityItemKind         `json:"kind"`
        Reasons         []PriorityReason         `json:"reasons,omitempty"`
        GroupTier       int                      `json:"group_tier,omitempty"`
        CreatedAtMs     int64                    `json:"created_at_ms"`
        Historical      bool                     `json:"historical,omitempty"`
        Importance      int                      `json:"importance,omitempty"`
        Headline        string                   `json:"headline,omitempty"`
        DecisionID      string                   `json:"decision_id,omitempty"`
        EpisodeID       string                   `json:"episode_id,omitempty"`
        ReviewCheckin   bool                     `json:"review_checkin,omitempty"`
        Response        *ActivityResponseContent `json:"response,omitempty"`
        Message         *PriorityMessageRef      `json:"message,omitempty"`
        Form            *PriorityFormRef         `json:"form,omitempty"`
        Launch          *PriorityLaunchRef       `json:"launch,omitempty"`
        Actions         PriorityActions          `json:"actions"`
    }

    type PriorityDecisions struct {
        Incarnation       string         `json:"incarnation"`
        Revision          uint64         `json:"revision"`
        Items             []PriorityItem `json:"items"`
        Count             int            `json:"count"`
        WaitingSessionIDs []string       `json:"waiting_session_ids"`
    }

    type PriorityActivity struct {
        Incarnation    string         `json:"incarnation"`
        Revision       uint64         `json:"revision"`
        ReadThroughSeq uint64         `json:"read_through_seq"`
        HighWaterSeq   uint64         `json:"high_water_seq"`
        UnreadCount    int            `json:"unread_count"`
        Items          []PriorityItem `json:"items"`
    }

    func ProjectPriority(in PriorityProjectionInput) (PriorityDecisions, PriorityActivity)

In `go/internal/core/priority.go` and `go/internal/server/server_api_dashboard.go`, define the idempotent subject action request:

    type PriorityActionKind string

    const (
        PriorityActionDismiss         PriorityActionKind = "dismiss"
        PriorityActionAcknowledgeWork PriorityActionKind = "acknowledge_work"
    )

    type PriorityActionRequest struct {
        SessionID string             `json:"session_id"`
        ItemID    string             `json:"item_id"`
        Action    PriorityActionKind `json:"action"`
        EpisodeID string             `json:"episode_id,omitempty"`
    }

In `go/internal/core/relay_snapshot.go`, add to `RelayOperationalState` (protocol >= 128):

    LastReplyItemID      string `json:"last_reply_item_id,omitempty"`
    LastReplyItemOrdinal uint64 `json:"last_reply_item_ordinal,omitempty"`
    LastReplyItemKnown   bool   `json:"last_reply_item_known,omitempty"`

In `go/internal/store/database_decisions.go`, add (using the store's checked `*Transaction` wrapper):

    func DiscardSessionDecisionsInTx(tx *Transaction, sessionID string, nowMs int64) (withdrawn int, clearedCheckin bool, err error)

In `go/internal/store/database_materialized.go`, add (called only outside write transactions for pre-128 / Jev-disabled workers):

    func LastMaterializedTextAgentReplyID(connection Queryer, sessionID string, afterPosition uint64, throughPosition *uint64) (stableID string, ok bool, err error)

In `go/internal/reviewhost/review_host_host.go`, add:

    func (h TurnReviewHost) NotifySessionSuspended(ctx context.Context, sessionID string) error

In `web/src/api/types.ts`, mirror `PriorityDecisions`, `PriorityActivity`, `PriorityItem`, `PriorityActions`, and `PriorityActionRequest`, expose `priority_decisions?: PriorityDecisions` and `priority_activity?: PriorityActivity` on `SnapshotMetadata`, and add `{ action: 'priority-action'; priority_action: PriorityActionRequest }` to `ControllerAction`.


## Revision Log

- Revision 2 (2026-12-18): Integrated adversarial review from two independent oracles. Added durable `sessions.decisions_discarded_through_ordinal` watermark to eliminate `ActivityState` CAS races and post-resume late-rating resurrection; kept `reviewHost` as sole writer of `turn_review_state` with load-time + event-serialized clearing retaining `CheckinTarget = Card`; aligned real-suspend discard sites with `retireSessionKeepS3InTx` plus archive setters while preserving Move (`TemporaryStop`) across migration, store, and `workCompleteTransitions`; kept `DecisionSessionVisible` unchanged for Disconnected/Checkpointing/Parked/Move while refusing `propose_decision` on non-moving Stopped/archived sessions; split `PriorityView` into independently versioned `PriorityDecisions` and `PriorityActivity`; pinned coalesced Activity rows at `min(seq)` with `UnreadSeq = max(seq)`; simplified Dismiss to idempotent subject-based clearing; kept per-session follow-up drafts and Web grouped Decisions layout; added Desktop old-remote-daemon notice; split Milestone 1 into clean Milestones 1 and 2; and deferred all-0..5 worker rating transport to a dedicated tracking issue.
