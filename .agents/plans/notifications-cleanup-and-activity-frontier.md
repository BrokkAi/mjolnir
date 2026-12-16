# Activity-Wide Read Frontier, Explicit-Decision `?`, Decisions AFK, and Dismissal Cleanup

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This repository keeps its ExecPlan standard in `.agents/PLANS.md`. Maintain this document in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Mjolnir now separates the actionable **Decisions** inbox (open Decision Cards, live permission/elicitation forms, native input requests, and Work Complete notices, after commit `a066dd5322` moved GLiDE-inferred questions out of Decisions) from the chronological **Activity** feed across all sessions. Four inconsistencies from the older per-session notification design remain:

1. **Activity unread state is split between per-session conversation receipts and ephemeral client-local memory.** Opening a single session conversation advances `ViewedThroughEventOrdinal`, which removes `Important` entries on relay reconnect (`session_manager_actor.go:3231-3260`), inside TUI local card filtering (`tui/ingest.go:744-774`, using `math.MaxUint64` for any on-screen conversation), inside TUI `!` downgrading and workspace "Mark all read" (`tui/dashboard_sessions.go:177-186,1505-1563`), and inside `daemon_attention.go`. Meanwhile, Activity's unseen counter lives only in process memory (`d.viewedActivity` in TUI and `seen` in Web/Desktop), so reading Activity on Desktop does not clear unseen Activity in the terminal or on phone, and restarting any client resets its unseen count.
2. **GLiDE-inferred questions still raise `?` on the dashboard even though Decisions no longer holds them.** Commit `a066dd5322` moved GLiDE-inferred questions back to Activity-only, but `daemon_attention.go` still sets `SessionAttentionNeedsInput` (`?`) for them. Removing generic "Dismiss notification" controls would strand false `?` badges with no Decisions card and no way to clear them.
3. **AFK "Waiting for you" lists diverge from Decisions.** When AFK is active, the terminal dashboard lists `AttentionLevelWaiting` rows from `AttentionQueue()` (omitting Work Complete and muted review check-ins while including inherited waiting ancestors), and Electron Desktop lists `needs_input` rows plus countable Decision Cards (also omitting Work Complete and bypassing the shared Decisions projection).
4. **Legacy "Dismiss notification" controls and an inherited-waiting Web Activity bug remain.** Session menus in TUI and Desktop, TUI's workspace "Clear notifications" and Resume dialog shortcut, and Web Activity's collapsible `NotificationItem` Dismiss button still expose generic notification dismissal. Separately (`BrokkAi/mjolnir#2164`), Web's cardless `needs_input` Activity fallback creates phantom Activity entries and broken Desktop "Send & Next" targets for ancestors that only inherited waiting status from a child's elicitation.

After this plan is implemented, a single daemon-owned, SQLite-persisted 1,000-entry Activity feed and global read cursor (`activity_read_through_seq`) govern Activity membership, arrival order, unseen counts, `!` clearing, and worker `Important` stack reclamation across TUI, Web, Desktop, and phone, while keeping viewed updates visible and readable in Activity (even after worker pruning). Opening an individual session conversation updates only that session's conversation scroll receipt (`ViewedThroughEventOrdinal` / `client_read_frontiers`) and clears its `•` unread dot without advancing Activity. Dashboard `?` (`SessionAttentionNeedsInput`) is reserved for explicit pending Decisions/requests (open visible Decision Cards, live permission/elicitation forms, native input requests, review questions, and inherited waiting from a child with such a request); GLiDE-inferred questions project as Activity `Important` (`!`) updates that clear when Activity is read. AFK "Waiting for you" in both TUI and Desktop displays the exact Decisions session list. All generic "Dismiss notification" and workspace "Clear notifications" controls are retired while preserving Decisions Dismiss, Mute/Ignore, and a narrow **"Dismiss failure"** action scoped strictly to recorded failed sessions (`NotificationDismissalFailure`). Tracked in `BrokkAi/mjolnir#2163` and `BrokkAi/mjolnir#2164`.

## Progress

- [x] (2026-12-15 22:35Z) Completed read-only reconnaissance across Go daemon/store/TUI, Web viewer, and Electron Desktop (`#2163` remnants, per-session receipts, worker pruning, AFK modals, and Waterfall Activity).
- [x] (2026-12-16 03:21Z) Conducted two-oracle audit of initial plan draft and synced `master` to `84c0a208be` (incorporating `decisionCardQuestionsRevision = 207` and `a066dd5322` keeping GLiDE-inferred questions out of Decisions).
- [x] (2026-12-16 03:56Z) Confirmed user product decision (`dec_47ee1ddb3bb6b38b8b6e59d4871dbc77` -> `sync_all_explicit_q_only`): full daemon-owned Activity feed + global read frontier synced across all clients/restarts while keeping viewed items visible, dashboard `?` restricted to explicit Decisions/requests (GLiDE-inferred questions clear via Activity read frontier), and narrow "Dismiss failure" replacing generic "Dismiss notification".
- [x] (2026-12-16 04:00Z) Rewrote ExecPlan `.agents/plans/notifications-cleanup-and-activity-frontier.md` against `db960d837f` (`workCompleteIgnoredRevision = 208`, next revision `209`) incorporating all oracle structural corrections and user decisions.
- [x] Milestone 1: Independent quick wins (can ship first or sequentially) — AFK "Waiting for you" = Decisions in TUI and Desktop, plus `#2164` subtractive fix for inherited child-elicitation Activity fallback.
- [x] Milestone 2: SQLite schema revisions 209, 212 and 213 (`activity_feed_entries`, `activity_read_frontier`, `session_activity_cutoffs`), daemon Activity feed owner, explicit-Decision `?` narrowing, retained-selector lazy message lookup, and `POST /api/v1/activity/read`.
- [x] Milestone 3: Wire transport & client adoption across Go TUI, Web, and Electron Desktop (replacing client-local queues/seen sets and removing all conversation-receipt leaks into Activity/Important).
- [x] Milestone 4: Retire generic "Dismiss notification" / "Clear notifications" controls across TUI, Desktop, Web Activity, docs, and l10n while retaining narrow "Dismiss failure", Decisions Dismiss, and Mute/Ignore; run full validation.

## Surprises & Discoveries

- Observation: Immediately pruning worker `NotificationStack` Important entries upon viewing Activity erases items from the Activity list while the operator is reading them and breaks lazy message loading with HTTP 404.
  Evidence: Both `go/internal/tui/priority.go:569-581` and `web/src/features/notifications/notificationsLogic.ts:348-356` drop entries absent from live `NotificationCard`s; `web/src/features/notifications/NotificationItem.tsx:30-48` lazy-loads on scroll intersection; `go/internal/server/server_handlers.go:598-625` returns 404 once an entry leaves `session.NotificationCard.Entries`; TUI hydrates asynchronously (`go/internal/tui/notifications_pane.go:1710-1746`). Separating read state (clearing unseen count and `!`) from retained Activity feed membership solves this cleanly without copying message bodies: the daemon retains compact event references (including transcript message selectors) for the 1,000-entry window and authorizes lazy transcript reads against either the live `NotificationCard` or the retained `ActivityFeed`.

- Observation: Two additional per-session receipt paths outside `daemon_attention.go` silently erase Important entries when a user opens or reconnects to a session.
  Evidence: `go/internal/sessionruntime/session_manager_actor.go:3231-3260` submits `NotificationsRead(fresh.OperationalState(), record.ViewedThroughEventOrdinal)` on every relay attachment; `go/internal/tui/ingest.go:751-774` locally strips `Important` entries using `card.UnreadThrough(viewedThrough)` with `math.MaxUint64` for any on-screen conversation; `go/internal/tui/dashboard_sessions.go:177-186` downgrades served `!` to Idle by local receipt; `dashboard_sessions.go:1525-1538` collects `Important` ordinals in workspace `markAllRead`. All four must be decoupled from `ViewedThroughEventOrdinal`.

- Observation: Commit `a066dd5322` ("Keep GLiDE-inferred questions in Activity and out of Decisions") landed on `master` (`84c0a208be`), changing Web `DecisionEntry` to `'decision' | 'elicitation' | 'native' | 'work_complete'`, removing GLiDE question dismissal from `FollowUpCard.tsx`, and changing TUI `entryIsGlideQuestion` (`go/internal/tui/notifications_pane.go:506-508`) to `entry.event.kind != priorityEventCompletion && ...`.
  Evidence: Direct source read at `84c0a208be`. Combined with user decision `dec_47ee1ddb3bb6b38b8b6e59d4871dbc77` (`sync_all_explicit_q_only`), GLiDE-inferred questions no longer raise `?` and instead project as `Important` (`!`) Activity updates cleared by the Activity read frontier.

- Observation: `RelayNotificationStackProtocol` is protocol `71` (`go/internal/core/relay.go:230-231`), and `RelayCommandNotificationsRead` (`go/internal/core/relay_snapshot_commands.go:721-732`) deletes only `entry.Kind == NotificationKindImportant && entry.CompletedOrdinal <= through`. Existing workers keep inferred `NotificationKindNeedsInput` entries on their stack until the next user prompt (`clearNotifications` at `relay_snapshot_assessment.go:59-67`).
  Evidence: Direct read of `relay.go`, `relay_snapshot_commands.go`, and `relay_snapshot_assessment.go`. Filtering both `NotificationKindImportant` and GLiDE-inferred `NotificationKindNeedsInput` completions against the daemon's durable `session_activity_cutoffs.important_read_through_ordinal` immediately clears `!` and unread Activity on all existing workers with zero `mj-worker` protocol changes.

- Observation: Deleting inactive read rows from an `activity_events` table breaks FIFO invariants (1,001 live keys churn forever, checkpoint/disconnect/mute/restart resurrects read rows, and `INSERT OR IGNORE` can advance `sqlite_sequence`), while sending an unbounded `map[string]uint64` inside `RuntimeMetadata` resends all keys on every unrelated metadata tick (`daemon_feed.go:181-225`, `runtime_feed.go:1831-1849`).
  Evidence: Oracle audit verified `daemon_feed.go:633-665,727,788-808,928-935`, `daemon_attention.go:26-115,228-295`, and `runtime_feed.go`. Keeping one bounded ordered daemon `ActivityFeed` slice (<= 1,000 retained refs) with monotone `evicted_through_seq`, durable compact `evicted`/`suppressed` rows while still live, structured identity columns (never parsing colon-delimited strings, since native request IDs and Work Complete episode IDs contain colons), and dedicated revision-gated publication avoids all of these hazards.

- Observation: `daemon_feed.go`, `daemon_attention.go`, and `pruneReadNotifications` short-circuit when only a store-side table changes unless the committed Activity revision and changed per-session cutoffs are wired into their change-detection inputs.
  Evidence: `daemon_feed.go:633-665,727,788-808`, `daemon_attention.go:26-115,228-295`.

- Observation: Browser launch failures live outside `runtimePublication()` in a separate 16-item browser list (`daemon_browser.go:77-111`, `server_runtime_publication.go:91-104`) and are not shown in TUI's Activity stream (TUI uses its own launch dialog).
  Evidence: Direct source check and oracle audit. Keeping browser launch failures outside `activity_read_through_seq` prevents TUI from silently marking Web-only launch failures read.

- Observation: Removing generic session-menu `"Dismiss notification"` strands failed/unreachable sessions in TUI and Desktop (`tui/pane_controls.go:278-281`, `desktop/src/app/SessionMenu.tsx:84-91,143`, `tui/resume.go:1351,2649-2652,3293-3294`), because TUI Activity cards have no dismiss button and some failed rows cannot resume (`tui/tests_test.go:2290-2313`).
  Evidence: Direct source check at `84c0a208be`. Keeping a narrow **"Dismiss failure"** action scoped strictly to `NotificationDismissalFailure` targets across TUI, Desktop, and Web Activity prevents any dead end (`AGENTS.md`).

- Observation: `go/internal/client/http_dashboard.go` does not exist (terminal client uses `go/internal/client/http_terminal.go:203-216`); Web metadata type is `SnapshotMetadata`, not `ViewerMetadata` (`web/src/api/types.ts:964,1000,1035`); Web has `npm --prefix web run l10n -- --update` (not `l10n:update`); Go l10n catalogs update via `go -C go/scripts/l10ncheck run . -update ../..`; user docs mention old dismiss controls in both `docs/src/content/docs/notifications.md` and `docs/src/content/docs/sessions.md:54,160,173-177` (plus `es/`, `fr/`, `pt-br/` translations).
  Evidence: Direct file verification at `84c0a208be`.

## Decision Log

- 2026-12-16. In decision `dec_bd7c908f07c2f44cc6b4df7dc4c8dde2` the user chose daemon publication as the boundary. The session manager retains its original latest-view mailbox. Replaced actors lose undelivered views. Activity does not replay worker journals to reconstruct requests or replies that appeared and disappeared entirely between published views. A new native prompt receives a new sequence even when it reuses a timestamp and request ID. Live prompt lookup ignores historical rows.

- 2026-12-16. The session loop captures each view it accepts from the session manager before accepting the next. This removes a second predicate for which updates can produce Activity events, including transient failures and legacy workers. The serialized Activity writer applies its current completion cutoff even to older queued projections.

- 2026-12-16. The user prioritized a single append path and accepts occasional replay duplicates. `liveActivity` lists all live sources both for capture and publication. `activityCandidates` sends committed arrivals and live controls through the same insertion function. The native source reports changes by pending ID because it publishes snapshots, including when an unrelated field changes. The FIFO does not compare prompt text. A live control can change the payload at the position reserved by its arrival.

- 2026-12-16. Keep native request arrivals with the writer transaction that raises them. Consume the durable prefix in the Activity transaction. Drain remaining captured transitions at daemon shutdown after producers stop and before the database writer closes.
- 2026-12-16. In review check-in `dec_2951c5440d7ead550b3f6323300eafac`, the user withdrew the request to suppress Work Complete in an active conversation. Terminal input handling stays unchanged. Go to Session on the card still dismisses that episode. The event stays in Activity and the Activity read frontier does not change.

- 2026-12-16. The user selected the three FIFO corrections together in round 11. A worker form change triggers a capture before the next view arrives. The Activity writer consumes queued transitions in order, including those that resolved during a commit. Review questions and their answers stay visible on muted sessions. Browser launch events keep their text through restart, dismissal and displacement from the 16 live alerts. Only live alerts have a dismissal action.
- 2026-12-16. The user requested the transcript Markdown renderer in Activity and Priority, with a blank line between the background and recommendation on a proposed Decision Card. Verify the narrow preview, soft-wrap copy, and both the inline and Priority views.

- 2026-12-16. The user clarified again that Activity records arrivals. A question remains in its original position after an answer, dismissal, session error or recovery. The visible card supplies controls while a stored headline makes the question readable independently. Forms, work completions and failures retain their own text when their controls expire. Releasing a reused live key leaves a read-only event at the original sequence. This supersedes the earlier instructions about deleting resolved events. Browser launch failures have the same FIFO lifetime as other events.

- 2026-12-16. The user selected immediate retirement of an evicted reply’s Activity reminder. Only unread replies still retained in Activity can block the per-session cutoff. Removing the reminder leaves conversation receipts and explicit Decisions alone. During reconnect a request’s display session can change, so only its holder’s published route determines whether to suppress it.
- 2026-12-16. The user asked to show their decision responses in Activity and to format TUI event ages with the helper already used for Decision Cards. The read-only events show the card headline, chosen option and note or dismissal.

- 2026-12-16. The user clarified in the review check-in that Activity is one FIFO stream. A session may contribute several simultaneous forms. Project requests before choosing a session summary and keep the order of pending requests when timestamps tie. A reviewer’s permission mirrored by its host has one event identity. Keep the pending prompt with a retained form so an Activity read during daemon restart can display the form before its worker reconnects. Keep the prompt after resolution until eviction or suppression. Completion text still loads by selector from the transcript. The daemon assigns one FIFO sequence to every arrival, including browser launch alerts. Launch alerts retain their browser-local read behavior because the terminal never displays them. The daemon persists the error text, workspace and sequence, even for attempts that never created a session. A request keeps the same position through display changes, even when an ancestor takes over for a muted child. A recorded failure uses its session transition time. A live condition without a recorded time uses the first daemon observation. These choices follow the user’s fifth review check-in.
- 2026-12-16. The browser and terminal send the Activity publication’s daemon incarnation with read requests. The daemon rejects requests from a previous incarnation. The terminal cancels its writer and discards late acknowledgements on a feed reset.

- Decision: Make the daemon the sole owner of Activity feed membership, arrival order, 1,000-entry monotone eviction, mute suppression, and the single durable global read cursor (`activity_read_through_seq`), stored in SQLite revision 209 (`activityFrontierRevision = workCompleteIgnoredRevision + 1`, using package-level `submitDatabaseWrite`). Keep per-session `ViewedThroughEventOrdinal` and `client_read_frontiers` strictly for conversation scroll position and the dashboard `•` unread dot.
  Rationale: Satisfies user decision `dec_47ee1ddb3bb6b38b8b6e59d4871dbc77` (`sync_all_explicit_q_only`) and `AGENTS.md`'s single-owner rule. Eliminates three drifting Activity queues (daemon/TUI/Web), syncs Activity unread counts across TUI, Desktop, Web, and phone for all Activity event kinds, survives client and daemon restarts, and keeps viewed entries readable in the 1,000-entry window even after worker `NotificationsRead` reclaims stack space.
  Date/Author: 2026-12-16 / User (`dec_47ee1ddb3bb6b38b8b6e59d4871dbc77`) + Parent

- Decision: Seed `session_activity_cutoffs.important_read_through_ordinal` once inside the revision-209 migration from existing `sessions.viewed_through_event_ordinal`, and seed `activity_read_frontier.read_through_seq = 0`.
  Rationale: Preserves every already-read historical Important update immediately at startup before any worker connects or any card/push publishes, without a racy first-sweep backfill that could silently mark unrelated open decisions, forms, or newly arrived updates as read.
  Date/Author: 2026-12-16 / Parent (from Oracle 1)

- Decision: Advance each session's `important_read_through_ordinal` only across the **covered prefix** of that session's Activity completions (ordering same-session completions by `completed_ordinal` and stopping at the first uncovered completion), and clear muted-session historical completions on unmute via `session_activity_cutoffs` + durable per-entry `suppressed` state rather than advancing global `activity_read_through_seq`.
  Rationale: Prevents an out-of-order higher ordinal from deleting a lower-ordinal unseen Important entry on the worker (`relay_snapshot_commands.go:721-731`), and ensures unmuting one session never marks unrelated sessions read for other clients.
  Date/Author: 2026-12-16 / Parent (from Oracle 1 & 2)

- Decision: Narrow `SessionAttentionNeedsInput` (`?`) to explicit pending Decisions/requests (open visible Decision Cards, live permission/elicitation forms, native input requests `form.source == "native"`, review questions, and inherited waiting from a child with such a request). Project GLiDE-inferred `NeedsInput` completions as `Important` (`!`) Activity updates cleared by the Activity read frontier, with no `mj-worker` protocol change.
  Rationale: Matches commit `a066dd5322` (GLiDE-inferred questions live in Activity, not Decisions) and user choice `sync_all_explicit_q_only`. Note the exact boundary: dashboard `?` means an explicit pending request/Decision (with two documented exceptions preserved on purpose: Work Complete is an idle follow-up in Decisions without `?`, and `Failed`/`Unreachable` outranks an open Decision Card at `daemon_attention.go:920`). Because inferred questions clear cleanly through the Activity read frontier without needing Dismiss, `question-dismissed` FP logging is no longer triggered for GLiDE guesses.
  Date/Author: 2026-12-16 / User (`dec_47ee1ddb3bb6b38b8b6e59d4871dbc77`) + Parent

- Decision: Retire all generic `"Dismiss notification"` and workspace `"Clear notifications"` controls across TUI, Desktop, and Web Activity while keeping a narrow **"Dismiss failure"** action rendered strictly when the daemon publishes an exact `NotificationDismissalFailure` target, alongside Decisions Dismiss (Decision Cards, Work Complete) and Mute/Ignore (`NotificationsIgnored`). Stop emitting `NotificationDismissalReadThrough` while keeping its decoder and existing conversation-receipt handler for upgrade handoff compatibility (never routing it to global Activity read).
  Rationale: Removes every redundant notification-dismissal remnant without stranding failed/unreachable sessions whose only other exit in TUI/Desktop would be Destroy.
  Date/Author: 2026-12-16 / Parent (from Oracle 1 & 2)

- Decision: Order Milestone 1 (AFK = Decisions + `#2164` subtractive fix) first so it can be implemented, reviewed, and landed independently ahead of Milestones 2–4 if desired.
  Rationale: Milestone 1 has zero dependency on the Activity frontier schema or transport, delivers immediate user-visible fixes, and keeps review diffs small and independently pushable (`AGENTS.md`).
  Date/Author: 2026-12-16 / Parent (from Oracle 1 & 2)

- Decision: Keep browser launch failures (`daemon_browser.go:77-111`) separate from `activity_read_through_seq` for read tracking. Web and Desktop use the daemon sequence and retained payload for ordering and display.
  Rationale: TUI never renders browser launch failures in its Activity stream (it uses a dedicated launch dialog), so folding them into `activity_read_through_seq` would allow opening Activity in TUI to silently mark Web-only launch failures read without the user ever seeing them.
  Date/Author: 2026-12-16 / Parent (from Oracle 1)

## Outcomes & Retrospective

Regression tests retain a reply cleared by the next prompt before a writer pass and keep three simultaneous native requests in order as the middle request closes. The phone browser test finishes two sessions together while one conversation is visible. Both notices stay in Decisions until Open Session dismisses the selected episode.

The transition regression records two forms using the same request ID, both answered before the writer runs, followed by 17 launch failures. It verifies that all 19 entries retain their original order and content after reload. Separate tests cover review answers on muted sessions in SQLite, daemon projection, TUI and Web.

Revision 213 adds an immutable creation sequence to Decision Cards and stores the last processed decision sequence with the Activity read position. The migration starts there to avoid replaying old answers. The daemon reads openings and answers in commit order, including those of cards resolved between captures. It writes their FIFO entries and the processed position together. The tests exercise a note, option with note, dismissal, retries, restart and an open card carried across upgrade. The phone test verifies that response entries have no reply editor.

Tests exercise a delayed Decision Card, recovery, resolution, reused form IDs, worker reconnection, two successive failures and restart. The TUI formats event ages using the same localized helper as Decisions. The server preserves receipt and eviction order across routing changes. A regression checks the 1,001st event retires an older reply’s reminder independently of conversation read state.

Plan revised against `origin/master` `84c0a208be`, audited by both oracles, and approved on product choices (`dec_47ee1ddb3bb6b38b8b6e59d4871dbc77`). Milestone 1 uses Decisions for AFK ordering and limits Activity to published payloads and failures. The TUI golden now excludes both classifier-only rows. Web tests, Desktop selector tests and TUI goldens passed.

Milestones 2 and 3 ship together so the daemon and its clients agree on who advances the read position. Revision 212 follows internal inference at 210 and transcript history at 211. It separates the upgrade-only cutoff for Important replies from explicit Activity reads, preserving unanswered inferred questions on old workers. The upstream fixes for #2165 resolved the 90 baseline turn-status disagreements. The updated corpus verifies that inferred requests appear as Important across the dashboard and API.

The session and workspace controls now offer only the actions that apply to their target. Dismiss failure uses the exact failure identity even when a request is open in the same session. Decisions and Work Complete retain their own dismissal actions. The phone-sized browser regression checks two requests, a retained reply from another session and a failure in FIFO order, then dismisses just the failure. The terminal tests cover the same interleaving and the Resume shortcut. System notifications on Desktop offer Dismiss failure only for the matching failure generation, state and error. A pending failure dismissal leaves new requests and replies visible.

## Context and Orientation

Mjolnir consists of a Go control-plane daemon (`go/cmd/mj`, `go/internal/daemon`, `go/internal/store`, `go/internal/server`, `go/internal/wiretypes`, `go/internal/sessionruntime`), per-session data-plane workers (`go/cmd/mj-worker`, `go/internal/worker`), and three clients: the Go terminal dashboard (`go/internal/tui`, `go/internal/cli`), the React Web viewer (`web/src`, compiled into `go/internal/server/data/web/dist`), and the Electron Desktop app (`desktop/src`, which mounts the Web viewer inside native chrome).

Key terms and how they manifest in the repository at `84c0a208be`:

- **Decisions inbox**: Actionable items waiting for human input: open visible Decision Cards (`propose_decision`), live permission/elicitation forms (`has_decision_form`), explicit native input requests (`form.source == "native"`), and Work Complete notices (`verdict.work_complete`). Computed in TUI at `go/internal/tui/priority.go:674-775` and in Web/Desktop at `web/src/features/notifications/notificationsLogic.ts:381-525` (`decisionSessionGroups` + `flattenDecisionGroups`). Since `a066dd5322`, GLiDE-inferred questions are NOT in Decisions.
- **Activity feed**: Chronological stream of notable events across sessions (capped at 1,000 retained entries): open Decision Cards, live forms/native requests, Important and GLiDE-inferred completions, Work Complete notices, and failed/unreachable session alerts (plus browser launch failures shown in Web/Desktop). Before this change each client built its own queue and in-memory seen set: TUI in `go/internal/tui/priority.go:444-613` + `notifications_pane.go:946-980` (`d.viewedActivity`), Web/Desktop in `web/src/features/notifications/notificationsLogic.ts:235-366` + `web/src/stores/activitySinceViewed.ts` (`seen`).
- **Worker NotificationStack and pruning**: Workers at protocol >= `RelayNotificationStackProtocol` (`71`, `go/internal/core/relay.go:230-231`) keep a per-session `NotificationStack` of turn completions keyed by that session's relay ordinal `CompletedOrdinal` (`go/internal/core/attention.go:43-60`). `RelayCommandNotificationsRead` (`go/internal/core/relay_snapshot_commands.go:721-732`) removes only `Important` entries at or below `Through` and advances `NotificationsReadThrough`. `pruneReadNotifications` (`go/internal/daemon/daemon_attention.go:200-373`) submits it in the background; `session_manager_actor.go:3231-3260` also submits it on relay attachment using `record.ViewedThroughEventOrdinal`.
- **Per-session conversation read receipts**: Stored per client in `client_read_frontiers` and aggregated per session in `sessions.viewed_through_event_ordinal` (`go/internal/store/database_client_state.go:175-238`). Advanced by `MarkConversationRead` / `MarkWorkspaceRead` (`go/internal/daemon/server_runtime_api.go:5193-5218,5251-5266`), `POST /api/v1/sessions/{session_id}/read-receipt`, and Web conversation scroll (`web/src/features/conversation/useConversationScroll.ts:349`). Drives `SessionAttentionUnread` (`•`) at `daemon_attention.go:375-386,851-856`.
- **Operator away (AFK)**: Durable daemon presence `core.OperatorPresence` in SQLite `operator_away` (`go/internal/store/database_operator_away.go:161-344`). While away, the daemon defers new questions/permissions once so agents keep moving. TUI renders the AFK modal in `go/internal/tui/operator_away.go:211-303`; Desktop renders the full-window overlay in `desktop/src/app/Away.tsx:29-101`.
- **Notification dismissal union (`core.NotificationDismissal`)**: Five sealed variants in `go/internal/core/attention.go:159-207`: `question`, `stack`, `work_complete`, `read_through`, and `failure`. Handled through both the terminal endpoint `POST /sessions/{session_id}/notifications/dismiss` (`go/internal/server/server_api_dashboard.go:464-500`) and the Web controller action `/api/v1/actions` `dismiss-notification` (`go/internal/server/server_actions.go:226-243`, `go/internal/daemon/daemon_actions.go:93-219`).
- **Write & revision architecture**: Store writes use package-level `submitDatabaseWrite` helpers (see `go/internal/store/database_work_complete.go:86-126`), never methods on a `*Database` receiver. `daemon_feed.go` captures coherent runtime snapshots under `r.feed.Lock()` (no SQLite I/O under locks!), caches incremental attention in `daemon_attention.go:26-115`, and pushes deltas to TUI via `daemonfeed/pollers_runtime_feed.go` + `daemon/pollers_remote.go` and to Web/Desktop via `server/server_viewer_types.go`, `server_viewer_wire.go`, and `server_viewer_feed.go`.

## Plan of Work

### Milestone 1: AFK "Waiting for You" = Decisions and `#2164` Inherited-Waiting Fix

Goal: Land the two self-contained, high-value fixes that do not depend on the Activity frontier refactor, keeping diffs small and independently reviewable.

1. **Unify TUI AFK "Waiting for you" onto Decisions (`go/internal/tui/operator_away.go:255-291`):**
   Replace the `dashboard.AttentionQueue()` loop filtering `AttentionLevelWaiting` with a reverse walk over `dashboard.priorityEntries(PriorityTabDecisions)` (from `len(entries)-1` down to `0`, because `buildPriorityEntries(PriorityTabDecisions)` reverses the slice so the highest-priority item is last). Deduplicate by `entry.sessionID` while keeping first-seen priority order (so open Decision Cards, live elicitations, and native input requests precede Work Complete notices, skipped cards sort behind ready ones, muted review check-ins are included, and inherited waiting ancestors without Decisions are excluded). Look up each session via `dashboard.state.Get().Sessions.GetShared(entry.sessionID)` and preserve the existing height-aware display limit (`min(max(inner.Dy()/4, 1), 5)`), `"  and %d more"` overflow line, and `"No sessions are waiting for you."` empty state. Also verify `notifications_pane.go:831-837` only includes Decision Cards where `!card.HiddenInPriority` so muted ordinary Decision Cards never leak into TUI Decisions or AFK. Update `go/internal/tui/render_tests_test.go` and `go/internal/tui/testdata/tests/golden/operator-away-dialog.txt` after inspecting the exact diff.

2. **Unify Desktop AFK "Waiting for you" onto Decisions (`desktop/src/app/Away.tsx:29-39`, `desktop/src/app/Chrome.tsx:106-116`):**
   Extract a shared selector hook (for example `useDecisionGroups()` in `desktop/src/app/decisions.ts` or alongside `Chrome.tsx`) used by both `Chrome.tsx`'s `useDecisionCount()` and `Away.tsx`'s `useWaiting()`. Inside that selector, call `decisionSessionGroups(visibleDecisionCards(cards, byId), byId, all.filter(hasLiveElicitation), acceptedWork, skipped)` — passing the fifth argument `skipped = useUiStore(state => state.skippedDecisionKeys)` exactly as `NotificationsView.tsx:305` does! In `useWaiting()`, deduplicate `groups` by `group.sessionId` after ordering (since deferred cards split into separate group entries) and return the ordered `SessionRow[]`. Add a focused test in `desktop/test/` proving the AFK session set equals the Decisions session set (open Decision Cards, live elicitations, native input requests, Work Complete, muted review check-ins, suspended sessions with open Decision Cards, and excluding unseen Important-only sessions and muted ordinary cards).

3. **Fix `BrokkAi/mjolnir#2164` subtractively in Web/Desktop Activity (`web/src/features/notifications/notificationsLogic.ts:144-170,224-229`):**
   In `inboxItems` and `hasFallbackActivity`, delete the legacy cardless `row.attention === 'needs_input'` and `row.attention === 'important'` branches, retaining `isFailedSession(row)` and `card ? (!card.entries.length && !card.form) : false`. Because Web and Desktop always talk to their bundled daemon, the daemon's `notification_card` map is the sole owner of published questions and Important updates, and intentionally omits `notification_card` for inherited-waiting ancestors (`daemon_attention.go:842-846`). Also remove the now-unnecessary `hasVisibleDecision` parameter from `hasFallbackActivity` and the hidden-fallback workaround in `web/src/stores/activitySinceViewed.ts` (since cardless `needs_input` no longer generates a fallback entry at all). Because Desktop Send & Next (`desktop/src/app/Conversation.tsx:134`) reads `actionablePriorityEntries`, fixing `inboxItems` / `hasFallbackActivity` fixes both Activity unseen counts and Send & Next in one place. Add unit tests covering an inherited waiting ancestor (with `attention: 'needs_input'`, `notification_card: null`), a muted child whose form is promoted to one unmuted ancestor, a cardless open Decision Card owner, and a pre-stack question (which still synthesizes a `NotificationCard` at `daemon_attention.go:1076-1098`). Rebuild `go/internal/server/data/web/dist`.

### Milestone 2: Daemon-Owned Bounded Activity Feed, Global Read Frontier, and Explicit-Decision `?`

Goal: Make the daemon the single durable owner of the 1,000-entry Activity feed, its global read frontier (`activity_read_through_seq`), and per-session Important read cutoffs; narrow dashboard `?` to explicit Decisions/requests; and keep viewed updates readable after worker stack pruning.

1. **SQLite schema revision 209 (`go/internal/store/database.go`, `database_schema.go`, new `database_activity_frontier.go`):**
   Define `const activityFrontierRevision int64 = workCompleteIgnoredRevision + 1` (recheck `schemaVersion` after any merge; follow `.agents/docs/schema-migrations.md` strictly with no SQLite enum `CHECK` constraints and large text columns last). Create three small `STRICT` tables in one `TransactionImmediate`:
   - `activity_read_frontier`: singleton row (`id INTEGER PRIMARY KEY CHECK (id = 1)`, `read_through_seq INTEGER NOT NULL`, `high_water_seq INTEGER NOT NULL`, `evicted_through_seq INTEGER NOT NULL`, `updated_at_ms INTEGER NOT NULL`), seeded with `(1, 0, 0, 0, 0)`.
   - `session_activity_cutoffs`: per-session durable Important read floor (`session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE`, `important_read_through_ordinal INTEGER NOT NULL`, `updated_at_ms INTEGER NOT NULL`). Inside the revision-209 migration itself, seed one row per existing session with `important_read_through_ordinal = viewed_through_event_ordinal` from `sessions`! That preserves every previously read Important reply across upgrades immediately before the first worker connects or any card/push publishes. Also seed new sessions at `0` on insert (or default missing rows to `0`).
   - `activity_feed_entries`: compact typed Activity references (`seq INTEGER PRIMARY KEY AUTOINCREMENT`, `event_key TEXT NOT NULL UNIQUE`, `kind TEXT NOT NULL`, `session_id TEXT NOT NULL`, `state TEXT NOT NULL`, `still_live INTEGER NOT NULL`, `completed_ordinal INTEGER NOT NULL`, `completed_at_ms INTEGER NOT NULL`, `raised_at_ms INTEGER NOT NULL`, `failure_gen INTEGER NOT NULL`, `created_at_ms INTEGER NOT NULL`, `decision_id TEXT NOT NULL`, `episode_id TEXT NOT NULL`, `holder_id TEXT NOT NULL`, `request_id TEXT NOT NULL`, `message_id TEXT NOT NULL`, `failure_attention TEXT NOT NULL`). Validate `kind` (`decision` | `completion` | `form` | `work_complete` | `failure`) and `state` (`retained` | `evicted` | `suppressed`) in Go. Never parse concatenated colon-delimited strings back into fields—store structured columns and build `event_key` solely as an opaque unique key using length-prefixed or JSON-encoded tuple components so colons inside native request IDs or Work Complete episode IDs can never collide!
   Implement package-level store functions via `submitDatabaseWrite` (modeled on `database_work_complete.go:86-126`):
   - `LoadActivityFeedState() (ActivityFeedState, error)` (startup load into daemon cache).
   - `ReconcileActivityFeed(candidates []ActivityFeedCandidate, unmutedSessions map[string]struct{}, connectedSessions map[string]bool, nowMs int64) (ActivityFeedReconcileResult, error)`:
     * All mutations run in one `TransactionImmediate`. If nothing changed, do zero writes and return `Changed: false` (preventing empty commits and revision churn).
     * For each candidate whose `event_key` already exists: refresh mutable metadata in place (such as `message_id` settling from empty/locating to a stable ID, or `raised_at_ms` settling from 0 to a known timestamp) without changing its `seq` or `state`, and mark `still_live = 1`.
     * For any genuinely new candidate (not already present as `retained`, `evicted`, or `suppressed`): sort newly arriving candidates deterministically by one shared daemon comparator (matching historical timestamp order, ordinal precedence for same-session completions, first observation time for undated failures, and deterministic tie-break on kind + structured ID), then insert ONLY the new rows (never `INSERT OR IGNORE` over existing rows, so `sqlite_sequence` never advances spuriously). If the candidate belongs to a session in `unmutedSessions` and is NOT a `review_checkin` Decision Card, insert it with `state = 'suppressed'` (and advance that session's `session_activity_cutoffs.important_read_through_ordinal` across its covered prefix for suppressed completions so muted historical `!` clears without advancing global `read_through_seq`!). Otherwise insert with `state = 'retained'` and advance `high_water_seq`.
     * **Keep viewed `completion` entries retained while in the 1,000-entry window:** Like requests, work completions and failures, a `completion` row (`Important` or GLiDE-inferred completion) stays `state = 'retained'` even after `NotificationsRead` prunes it from the worker stack—it is evicted ONLY when the retained window exceeds 1,000 entries (advancing monotone `evicted_through_seq`, flipping overflow rows from `retained` to `evicted`, and deleting non-live evicted rows). That guarantees opening Activity NEVER erases updates off screen and lazy transcript reads stay authorized for the entire 1,000-entry retained window!
     * **Durable eviction/suppression without resurrection:** For non-completion kinds (`decision`, `form`, `work_complete`, `failure`), mark rows absent from `candidates` as `still_live = 0` ONLY when the observation is authoritative for that session (session removed, Decision Card resolved, Work Complete cleared, or worker connected and no longer reporting the form/failure—NOT during daemon startup reconnect, checkpointing, transitions, or temporary mute!). Delete non-retained rows only once `still_live = 0` (and for `completion` rows, only once evicted AND `completed_ordinal <= important_read_through_ordinal`). Thus 1,001 live keys never churn, and disconnecting/checkpointing/muting/restarting never resurrects an evicted or suppressed item.
     * **Failure episodes:** Derive `failure_gen` from the daemon's recorded failure generation when present; for unreachable/unrecorded failures, persist an active failure episode across daemon restarts while the session stays failed/unreachable, minting a new episode only after an observed healthy/connected recovery (ignoring transient startup disconnects).
   - `AdvanceActivityReadThrough(throughSeq uint64, nowMs int64) (ActivityReadAdvanceResult, error)`:
     * Clamps `throughSeq` to `min(throughSeq, high_water_seq)` and monotonically raises `read_through_seq = max(read_through_seq, clamped)` in one `TransactionImmediate`.
     * For every session that has `completion` rows in `activity_feed_entries` with `seq <= new_read_through_seq`, recompute the session's **covered prefix** of `completed_ordinal`s: sort that session's `completion` rows ascending by `completed_ordinal`, and advance `session_activity_cutoffs.important_read_through_ordinal` up to the highest `completed_ordinal` where EVERY completion at or below it has `seq <= new_read_through_seq` (or already evicted or suppressed). Stop at the first uncovered completion so a higher-ordinal read entry never deletes a lower-ordinal unseen Important entry on the worker!
     * Return `Changed`, the updated `ActivityFeedState`, and the exact list of `ChangedCutoffSessionIDs`.

2. **Narrow dashboard `?` to explicit Decisions/requests and switch daemon attention & pruning (`go/internal/daemon/daemon_attention.go`, `go/internal/sessionruntime/session_manager_actor.go`):**
   - In `daemon_attention.go`:
     * Keep `unreadFrontier` (`:375-386`) and `SessionAttentionUnread` (`•`, `:851-856`) driven by `record.ViewedThroughEventOrdinal`.
     * Read each session's durable `importantReadThrough` from the daemon's cached immutable `ActivityFeedState` snapshot (never reading SQLite under owner lock!).
     * In `notificationCard` (`:1060-1112`) and legacy pre-71 assessment projection (`:772-799`), filter BOTH `NotificationKindImportant` AND GLiDE-inferred `NotificationKindNeedsInput` completions (and pre-71 `semanticQuestion`) against `importantReadThrough` instead of `record.ViewedThroughEventOrdinal`. Project unread GLiDE-inferred completions as `NotificationKindImportant` (`!`), NOT `NeedsInput` (`?`). Raise `SessionAttentionNeedsInput` (`?`) and `NotificationCard.Badge = NotificationKindNeedsInput` ONLY when an explicit request exists: an open visible `DecisionCard`, a live permission/elicitation form (`card.Form != nil`, including `form.source == "native"` and review forms), or inherited waiting from a child with such an explicit request!
     * Stop emitting `NotificationDismissalReadThrough` (`:496-499,523-527,1072-1074`), and stop emitting `NotificationDismissalStack` / `NotificationDismissalQuestion` for GLiDE-inferred completions that have no explicit form.
     * Add `activityCutoffs` to `attentionProjection` comparison inputs (`daemon_attention.go:26-115` and `daemon_feed.go:928-935`) so any session whose `important_read_through_ordinal` changed is marked dirty and immediately clears `!` (revealing `•` if its conversation is still unread!).
     * In `pruneReadNotifications` (`daemon_attention.go:200-373`), drive `NotificationsRead(live, importantReadThrough)` from `session_activity_cutoffs.important_read_through_ordinal` (NOT `record.ViewedThroughEventOrdinal`), and include `ChangedCutoffSessionIDs` in the loop's dirty/wake set so `POST /api/v1/activity/read` immediately prunes workers even when no worker record or view changed! Preserve submission fencing, retry-after-close, no-spin, and clamping to live ordinal (`sessionruntime/session_manager.go:52-58`).
   - In `go/internal/sessionruntime/session_manager_actor.go:3231-3260`:
     * Remove the duplicate `NotificationsRead(fresh.OperationalState(), record.ViewedThroughEventOrdinal)` call on relay attachment (or read `important_read_through_ordinal` from committed state if reconnect-time pruning is retained, keeping one exact cutoff owner; removing the second writer and letting `pruneReadNotifications` handle connected workers on attach is simpler and guarantees one owner!).

3. **Keep lazy message loading working after worker pruning (`go/internal/server/server_handlers.go:551-635`, TUI hydration):**
   - In `server_handlers.go:notificationMessage`, if the requested `(message_id)` or `(through)` selector is not found in `session.NotificationCard.Entries`, also check whether it matches a retained `completion` entry for `sessionID` in the daemon's current `ActivityFeed` snapshot! If found, resolve its text using the exact same `readNotificationMessage` / transcript lookup helper. Do NOT allow arbitrary historical selectors outside the live card or retained 1,000-entry Activity feed, and do NOT store message bodies in SQLite.
   - Ensure TUI hydration (`go/internal/tui/notifications_pane.go:1710-1746`) hydrates retained Activity completion entries using the same selector fields (`MessageID` / `CompletedOrdinal`) from the daemon's `ActivityFeed` entry even after the live `NotificationCard` clears!

4. **Supervised Activity follower loop, coherent feed publication, and `POST /api/v1/activity/read` (`go/internal/daemon/daemon_activity_feed.go`, `daemon_feed.go`, `daemon_process_run.go`, `server/server_api_routes.go`, `server/server_api_dashboard.go`, `daemon/daemon_dashboard_api.go`):**
   - Add a supervised follower `runActivityFeedTracker` started after startup recovery and joined cleanly on shutdown in `daemon_process_run.go` (modeled on `runWorkCompleteTracker` and `runAlerts`), holding `core.UpgradeActivityUnlessDraining` only during SQLite writes (never under `feed.Lock` or owner lock!).
   - Derive candidate Activity refs once from a coherent runtime snapshot (matching all five kinds: open visible Decision Cards, live forms/native requests, unread completions before pruning, Work Complete notices, and failed/unreachable sessions; also tracking muted session transitions on the daemon so unmute suppression works identically for clients joining after unmute!).
   - On any `ReconcileActivityFeed` or `AdvanceActivityReadThrough` commit where `Changed == true`, atomically publish the new immutable `ActivityFeedState` snapshot, bump the committed `activityFeedRevision`, and wake `daemon_feed.go` (extending `daemon_feed.go:633-665,727,788-808` so read-only Activity advances bypass the unchanged-input short-circuit and republish deltas immediately!).
   - Register ONE shared mutation endpoint `POST /api/v1/activity/read` taking `{ "through_seq": <uint64> }` and returning `{ "read_through_seq": <uint64>, "high_water_seq": <uint64> }` through `server/server_api_routes.go`, `server/server_api_dashboard.go` (using admitted `dashboardMutation`), `daemon/daemon_dashboard_api.go`, and `client/http_terminal.go` (for TUI) + `web/src/api/client.ts` (for Web/Desktop).

### Milestone 3: Wire Transport and Client Adoption (Go TUI, Web, Electron Desktop)

Goal: Deliver the daemon's bounded `ActivityFeed` over both the terminal runtime feed and the Web/Desktop viewer stream, replace client-local queues/seen sets, and remove all client-side per-session receipt filtering of Activity/Important.

1. **Wire types and delta transport:**
   - In `go/internal/wiretypes/runtime_feed.go` and `runtime_metadata_equal.go`, define a dedicated immutable `ActivityFeed` struct (`Initialized bool`, `Revision uint64`, `ReadThroughSeq uint64`, `HighWaterSeq uint64`, `Entries []ActivityFeedEntry` where each entry carries `Seq`, `Kind`, `SessionID`, `CreatedAtMs`, plus its structured payload fields: `DecisionID`, `CompletedOrdinal`, `CompletedAtMs`, `Message`, `Holder`, `RequestID`, `RaisedAtMs`, `EpisodeID`, `FailureGen`, `FailureAttention`).
   - Carry `*wiretypes.ActivityFeed` on its own delta field (NOT inside `RuntimeMetadata` where unrelated `ServerTimeMs` or quota updates would resend all 1,000 entries!). Only send it on snapshot or when `ActivityFeed.Revision` changes. Use `Initialized: true` (or non-nil pointer) so clients explicitly distinguish an initialized empty feed from a legacy daemon that omits the field.
   - Wire through EVERY transport layer:
     * Terminal daemon feed: `go/internal/daemonfeed/pollers_runtime_feed.go:82-84`, `go/internal/daemon/pollers_remote.go:297-345` (both construction AND equality!), `go/internal/cli/dashboard_run.go:1150-1157` (bootstrap), and `go/internal/cli/dashboard_drains.go:567-573` (inside `BeginPriorityPublication` / `EndPriorityPublication`).
     * Web/Desktop viewer feed: `go/internal/server/server_viewer_types.go:212-214`, `go/internal/server/server_viewer_wire.go:32-58,409,499` (allowlist, wire shape, and deep copy!), `go/internal/server/server_viewer_feed.go:722-751` (clear-to-empty handling!), `go/internal/daemon/server_runtime_snapshot.go`, and `web/src/api/types.ts` (`SnapshotMetadata` / delta type).

2. **Go TUI adoption (`go/internal/tui/priority.go`, `notifications_pane.go`, `priority_view.go`, `ingest.go`, `dashboard_sessions.go`, `lib.go`, `go/internal/cli/dashboard_surface.go`, `cli/dashboard_actions.go`):**
   - **Remove per-session receipt leaks:**
     * In `go/internal/tui/ingest.go:744-774`, stop stripping `Important` entries via `card.UnreadThrough` and `math.MaxUint64` for `conversationsOnScreen`; preserve accepted-target cleanup (`:775-813`) and simplify the redundant card copy.
     * In `go/internal/tui/dashboard_sessions.go:177-186`, remove the `NotificationDismissalReadThrough` local `!` downgrade; in `markAllRead` (`:1505-1563`), collect ONLY `d.unreadFrontiers` (conversation unread `•`), stopping collection of `NotificationDismissalReadThrough` and `Important` card ordinals.
   - **Adopt daemon `ActivityFeed`:**
     * Add `activityFeed` revision to `activityInputs` (`tui/priority.go:456-474`). When `activityFeed != nil && activityFeed.Initialized`, construct the Activity deck directly in `activityFeed.Entries` order by using the independent form events and joining other live payloads (Decision Cards, session records, Work Complete notices) onto each compact daemon ref—and for retained `completion` refs whose worker stack was already pruned, render them directly from the ref's `CompletedOrdinal`, `CompletedAtMs`, and `Message` selector! Drop TUI's local `d.viewedActivity` (`notifications_pane.go:946-980`, `lib.go:1570`), arrival sorting, and local discard/unmute queue when the daemon provides `ActivityFeed`.
     * Compute `priorityTotals().unseen` as the count of entries in `ActivityFeed.Entries` with `entry.Seq > max(ActivityFeed.ReadThroughSeq, optimisticActivityReadThroughSeq)`.
     * **Whole-deck acknowledgement after visible draw:** Match the existing visible-draw trigger (`combined.go:673-675`, `priority_view.go:544-553`, `cli/dashboard_surface.go:198-215`)—only when `ViewingPriority() && PriorityTab() == PriorityTabActivity`, stream area is visible, and NO modal/AFK dialog covers it—record a pending desired `throughSeq = maxEntrySeq` and dispatch a coalesced async `DashboardActionAdvanceActivityRead` in `cli/dashboard_actions.go` (never blocking I/O in render!). Coalesce at most one in-flight request plus the greatest pending `throughSeq`; on failure or upgrade drain, roll back the optimistic floor and retry with backoff; reset optimistic state on daemon reconnect/switch. Keep Decisions operating on the uncapped actionable set.

3. **Web and Electron Desktop adoption (`web/src/stores/activitySinceViewed.ts`, `useSessionStore.ts`, `features/notifications/notificationsLogic.ts`, `NotificationsView.tsx`, `NotificationItem.tsx`, `desktop/src/app/App.tsx`):**
   - When the daemon publishes an initialized `activity_feed`, project the Activity list directly from `activity_feed.entries` joined with `sessionsById` and `decisionCards` (rendering retained `completion` refs even after `row.notification_card` clears so viewed updates never vanish and lazy `NotificationItem` message loading keeps working!). Join browser-local `visibleLaunchFailures` to the daemon’s ordered `launch` references by ID so TUI never marks Web-only launch failures read (keeping launch failures' existing local seen count distinct from `activity_read_through_seq`).
   - Compute the unseen Activity count from entries with `entry.seq > Math.max(feed.read_through_seq, optimisticReadThroughSeq)` plus unseen browser-local launch failures.
   - Advance the frontier with whole-deck acknowledgement (`markActivityRead(maxSeq)`) ONLY when `viewing && document.visibilityState === 'visible'` AND no covering modal/login screen or Desktop AFK overlay (`Away.tsx:70-73`, `App.tsx:702`) obscures Priority, AND after the initial snapshot + Decision Cards frame is coherent (never acknowledging an empty initial deck before Decision Cards arrive, guarding against stale `decisionCardsCursor`). Note: Web's non-modal AFK banner (`NotificationsView.tsx:488-492`) does not obscure the deck and does not block reading.
   - Coalesce in-flight `markActivityRead` requests (one in flight + greatest pending `throughSeq`), guard replies with `snapshotIncarnation` (`useSessionStore.ts:420-434`) so sign-out or daemon switch discards stale responses and resets `optimisticReadThroughSeq = 0`, and roll back / retry with backoff on network failure or upgrade drain.
   - Verify Desktop OS notifications (`desktop/src/app/App.tsx:173-225`, `web/src/stores/selectors.ts:17-29`) and TUI terminal bell (`go/internal/tui/notify.go:108-175`): because read Important entries leave live `NotificationCard` / `SessionAttentionImportant` while remaining in `ActivityFeed`, Desktop `attentionSessions` and TUI bell fire ONLY for genuinely unread updates and still notify on a subsequent Important update for the same session!
   - Verify mixed-stack safety: confirm native request / elicitation drafts and Skip keys use `(session_id, request_id)` (never mutable `NotificationStack.Revision`), so another client reading Activity and pruning an `Important` entry never strands an active draft or resets Skip!

### Milestone 4: Retire Legacy "Dismiss Notification" Controls, Keep Narrow "Dismiss Failure", Update Docs & L10n

Goal: Clean out every remaining generic "Dismiss notification" / "Clear notifications" UI control and obsolete `read_through` emission without stranding failed sessions or breaking Decisions dismissals and Mute/Ignore.

1. **Go TUI cleanup (`pane_controls.go`, `actions.go`, `palette.go`, `resume.go`, `dashboard_standby.go`, `lib.go`, `ingest.go`, `cli/dashboard_actions.go`, `cli/dashboard_io.go`):**
   - Replace generic `"Dismiss notification"` in the session row menu (`pane_controls.go:274-296`) with `"Dismiss failure"` enabled/shown ONLY when the daemon's dismissal target for that session is `core.NotificationDismissalFailure` (while keeping `"Open sub-agent question"` when `d.waitingChildOf(sessionID)` is true, `"Copy session ID"`, and `"New session with these settings"`).
   - Remove workspace `"Clear notifications"`, `dismissibleSessionsIn`, and `PaneOperationClearWorkspaceNotifications` (`pane_controls.go:298-321,330-342,428-438`, `cli/dashboard_actions.go:265-300`, `cli/dashboard_io.go:154,743,1269-1279`). If the workspace row menu has no remaining entries, do not open an empty menu.
   - Narrow `CommandIdDismissNotification` -> `CommandIdDismissFailure` (or restrict its availability predicate `dismissNotificationAvailableFor` strictly to `core.NotificationDismissalFailure` and relabel its command palette / Resume / standby copy to `"Dismiss failure"` / `"d: dismiss failure"` across `actions.go:77,175,500-527,1430,1459-1469,2159,2233,2333,2370-2378`, `palette.go:153,883`, `resume.go:1351,2649-2652,3293-3294`, `dashboard_standby.go:218-224`, `lib.go:708-713,1008-1009`, `ingest.go:692,1657`). Keep `CommandIdNotificationClear` intact for Decisions-tab Dismiss on Decision Cards and Work Complete, and preserve `notify.go:54-80` and single-session `beginDismissNotificationFor`.
   - Remove dead TUI GLiDE-question Dismiss button branch (`priority_cards.go:450`: keep Dismiss only for `entry.workComplete != nil` on ordinary cards, plus Decision Cards).

2. **Electron Desktop & Web Activity cleanup (`desktop/src/app/SessionMenu.tsx`, `web/src/features/notifications/NotificationItem.tsx`, `NotificationsView.tsx`):**
   - In `desktop/src/app/SessionMenu.tsx:84-91,113,143`, replace `dismissalTarget` + `"Dismiss notification"` with a narrow `failureDismissalTarget(row)` checking `row.notification_dismissal && 'failure' in row.notification_dismissal` (NEVER reading `row.notification_card.dismissal`!) and label the menu item `"Dismiss failure"`. Keep `"Ignore notifications"` / `"Stop ignoring notifications"` and the scoped Work Complete Ignore setting (`d71ee6f81e`) intact.
   - In `web/src/features/notifications/NotificationItem.tsx:146-301` and `NotificationsView.tsx:295-302,701-715`, remove `showDismiss` / `lastNotification` and generic `Dismiss` for ordinary Activity entries. Keep a narrow **"Dismiss failure"** action strictly when `part === 'fallback'` AND `row.notification_dismissal && 'failure' in row.notification_dismissal`, sending `{ failure: row.notification_dismissal.failure }` explicitly (never calling `dismissalTarget(row)` which prioritizes `row.notification_card.dismissal` and could clear a coincident form/card!). Keep `FollowUpCard` Dismiss for Work Complete (in Decisions and Activity, `NotificationsView.tsx:681-684`) and `DecisionCardItem` Dismiss in Decisions.

3. **Backend compatibility, docs, and localization catalogs:**
   - Keep `POST /sessions/{session_id}/notifications/dismiss` and `/api/v1/actions` `dismiss-notification` working for `work_complete` and `failure` (plus legacy `question`/`stack` if an older client sends them). Keep `core.NotificationDismissalReadThrough` decoding and its existing conversation-only receipt handler in `daemon_actions.go` (never routing it to global Activity read) so upgrade handoffs and older terminal clients never error.
   - Update user-facing documentation in `docs/src/content/docs/notifications.md`, `docs/src/content/docs/sessions.md:54,160,173-177`, and their `es/`, `fr/`, `pt-br/` translations to describe the shared Activity read frontier, Decisions-only `?`, Decisions-based AFK, and `"Dismiss failure"` (removing references to per-client read receipts and generic `"Dismiss notification"` / `"Clear notifications"`).
   - Regenerate both Go and Web localization catalogs:
     `go -C go/scripts/l10ncheck run . -update ../..`
     `npm --prefix web run l10n -- --update`
     `npm --prefix web run l10n`
   - Rebuild the embedded Web bundle (`npm --prefix web run build`) and update all affected tests and goldens (inspecting every golden diff).

## Concrete Steps

All commands run from the repository root. After each milestone, run compilation and focused tests first before committing and requesting review in parallel with full validation (`AGENTS.md`).

1. Milestone 1 focused validation (AFK + `#2164`):

       go/scripts/go-dev test ./internal/tui -run 'TestOperatorAway|TestAway|TestPriority' -timeout 5m
       npm --prefix web test -- src/features/notifications/__tests__/notifications.test.tsx src/features/notifications/__tests__/priority.test.tsx src/stores/__tests__/activitySinceViewed.test.tsx
       npm --prefix web run typecheck
       npm --prefix desktop run typecheck
       npm --prefix desktop test
       npm --prefix web run build

2. Milestone 2 focused validation (schema 209, daemon Activity feed, explicit `?`, lazy reads, pruning):

       go/scripts/go-dev test ./internal/store -run 'TestActivityFeed|TestMigration|TestSchema' -timeout 5m
       go/scripts/go-dev test ./internal/daemon -run 'TestActivityFeed|TestAttention|TestPruneRead|TestDismissNotification|TestCaptureRuntime|TestIncremental' -timeout 10m
       go/scripts/go-dev test ./internal/sessionruntime -run 'TestSubmissionFence|TestNotificationsRead|TestRelay' -timeout 5m
       go/scripts/go-dev test ./internal/server -run 'TestNotificationMessage|TestViewer|TestDashboard' -timeout 5m

3. Milestone 3 & 4 focused validation (transport, TUI, Web, Desktop, l10n, goldens):

       go -C go/scripts/l10ncheck run . -update ../..
       npm --prefix web run l10n -- --update
       npm --prefix web run l10n
       npm --prefix web run build
       go/scripts/go-dev test ./internal/wiretypes ./internal/daemonfeed ./internal/client ./internal/cli ./internal/tui -timeout 10m
       npm --prefix web test
       npm --prefix desktop test

4. Full pre-push validation across the integrated branch (run socket/loopback tests and `golangci-lint` outside sandbox when sandbox restricts sockets/cache):

       (cd go && mise exec -- golangci-lint run ./...)
       go/scripts/build.sh
       go/bin/mj --version && go/bin/mj-worker --version
       go/scripts/go-dev test ./internal/core ./internal/wiretypes ./internal/store ./internal/server ./internal/client ./internal/cli ./internal/daemonfeed ./internal/sessionruntime ./internal/tui -timeout 10m
       go/scripts/go-dev test ./internal/daemon -run 'TestActivityFeed|TestWorkComplete|TestAttention|TestVerdict|TestDismissNotification|TestDecision|TestPoller|TestViewer|TestCloseKind' -timeout 10m
       npm --prefix web run typecheck && npm --prefix web test && npm --prefix web run l10n
       npm --prefix desktop run typecheck && npm --prefix desktop test

## Validation and Acceptance

Every milestone must pass automated tests proving these observable behaviors and regression invariants:

1. **Activity-wide durable read frontier without vanishing updates or 404s:**
   - With session A (Important reply), session B (ordinary unread reply), and session C (Important reply), opening session A's conversation clears session A's conversation unread receipt (`ViewedThroughEventOrdinal`) without clearing `!` on session A, without removing session A's update from Activity, and without sending `NotificationsRead` to worker A. Opening session B's conversation clears session B's `•` dot.
   - Opening Priority -> Activity on client 1 (with no covering modal or Desktop AFK overlay) sends `POST /api/v1/activity/read`, immediately dropping unseen Activity to `0` on both client 1 and client 2 and clearing `!` on sessions A and C (revealing `•` on session C if session C's conversation has not been opened!).
   - Both viewed Important updates remain visible in Activity on client 1 and client 2, AND scrolling to lazy-load an off-screen Important update's full body succeeds (`HTTP 200`, never `404`) even after `pruneReadNotifications` has pruned worker A and worker C!
   - Restarting client 1, client 2, or the daemon preserves `Activity (0)` and the retained Activity list; a subsequent new Important update on session A immediately increments Activity to `1`, re-lights `!`, and fires a Desktop OS notification / TUI alert.
2. **FIFO, covered-prefix, mute/unmute, upgrade, and concurrency invariants:**
   - Fresh store, upgraded store with pre-existing read vs. unread Important entries (`sessions.viewed_through_event_ordinal` seeded once in migration 209), delayed worker attach, and a new event arriving during cutover all produce exact read state with no historical flood.
   - 1,001 simultaneously live items across repeated reconciliations and daemon restart cause zero churn, zero backfill of evicted entries, and zero resurrection across checkpointing, disconnect, parking, or mute/unmute.
   - Covered-prefix pruning: if session A has completion ordinal 10 (unseen seq 50) and ordinal 12 (read seq 40, or vice versa), reading through seq 45 never sends `NotificationsRead(12)` past unseen ordinal 10.
   - Unmuting a muted session suppresses pre-unmute history on the daemon (for all clients, including newly joining ones) and advances only that session's cutoff without advancing global `activity_read_through_seq`; muted `review_checkin` Decision Cards stay visible.
   - Concurrent/stale `POST /api/v1/activity/read`, lost acknowledgement, daemon upgrade drain, and sign-out/daemon switch never leave a stuck optimistic floor or corrupt a new store.
3. **Explicit-Decision `?` and Decisions-based AFK (`#2163`):**
   - A GLiDE-inferred question with no Decision Card, elicitation, or native request displays `!` (not `?`) on the dashboard, appears in Activity (not Decisions), and clears `!` and unseen count when Activity is read (even on existing protocol-71 workers).
   - Open visible Decision Cards, live elicitations, native input requests, and review questions display `?`.
   - Toggling AFK in TUI and Desktop lists the exact Decisions session set (open Decision Cards, live elicitations, native input requests, Work Complete, muted review check-ins, suspended sessions with open Decision Cards, ordered consistently with Decisions and respecting `skippedDecisionKeys`), and excludes unseen Activity-only sessions and inherited-waiting ancestors.
4. **`#2164` and narrow "Dismiss failure" cleanup:**
   - An ancestor with inherited `needs_input` and `notification_card: null` emits zero Activity fallback entries and is skipped by Desktop Send & Next.
   - No generic `"Dismiss notification"` or workspace `"Clear notifications"` appears in TUI session/workspace menus, TUI command palette, Desktop session menu, or Web Activity ordinary `NotificationItem` rows; failed sessions with `NotificationDismissalFailure` offer **"Dismiss failure"** across TUI (session menu + Resume `d: dismiss failure`), Desktop (`SessionMenu.tsx`), and Web Activity fallback failure cards (never dismissing a coincident live card!).
   - Regression updates verified across existing test suites and goldens: `daemon_attention_test.go`, `daemon_tests_close_kinds_store_test.go`, `daemon_tests_dismiss_notification_test.go`, `daemon_incremental_test.go`, `session_manager_submission_fence_test.go`, `runtime_metadata_equal_test.go`, `pollers_remote_test.go`, `server_viewer_store_test.go`, `store/database_schema_test.go`, `phone-session-snapshot.txt`, TUI `priority_activity_stream_test.go`, `notifications_pane_test.go`, `palette_test.go`, `tests_test.go`, `render_tests_test.go`, `pseudo_language_test.go`, `operator-away-dialog.txt`, `session-action-menu.txt`, `command-palette.txt`, `attention-navigation.txt`, `change-workspace-combobox.txt`, Web `activitySinceViewed.test.tsx`, `failureOccurrences.test.tsx`, `notifications.test.tsx`, `priority.test.tsx`, `tests/e2e/web/dashboard-inbox-composer.spec.js`, and Desktop `test/e2e/app.e2e.ts` (note `desktop/package.json` runs only `test/*.test.ts` by default, so check `app.e2e.ts` explicitly).

## Idempotence and Recovery

- Schema revision 209 (`activityFrontierRevision = workCompleteIgnoredRevision + 1`) is forward-only and idempotent across repeated daemon opens; seeding `session_activity_cutoffs` from `sessions.viewed_through_event_ordinal` runs inside the single migration transaction so partially migrated state is impossible.
- `ReconcileActivityFeed` is idempotent on identical runtime captures (zero SQLite writes and zero revision increments when unchanged).
- `POST /api/v1/activity/read` is monotonic and idempotent (`max(read_through_seq, min(through_seq, high_water_seq))`), so retries after dropped responses are always safe.
- Every milestone is independently committable and reversible before moving to the next.

## Artifacts and Notes

- Reconnaissance and oracle reports available in this repository's `.mj/agents/` directory (local to the planning clone):
  - `.mj/agents/0b01d55217cb8c5522a6498c8164d4b9/remnants.md` (old notification remnants inventory)
  - `.mj/agents/885a54f6ac5693fc16df12d336401b84/plan-recon.md` (read receipts, worker pruning, AFK inventory)
  - `.mj/agents/361f386a9a5bd806e28ee9376dc54791/` and `.mj/agents/18695c9d284539b1e55a8902abe8425c/` (two-oracle plan audit reports)
- Tracking issues:
  - `BrokkAi/mjolnir#2163`: Activity-wide read frontier, AFK Decisions alignment, and legacy dismissal cleanup.
  - `BrokkAi/mjolnir#2164`: Inherited child-elicitation `needs_input` Web Activity fallback.

## Interfaces and Dependencies

In `go/internal/store/database_activity_frontier.go` (package-level functions using `submitDatabaseWrite`, matching `database_work_complete.go`):

    type ActivityFeedKind string // "decision" | "completion" | "form" | "work_complete" | "failure"

    type ActivityFeedEntry struct {
        Seq              uint64
        EventKey         string
        Kind             ActivityFeedKind
        SessionID        string
        CreatedAtMs      int64
        DecisionID       string
        CompletedOrdinal uint64
        CompletedAtMs    int64
        Message          core.EntryMessage
        HolderID         string
        RequestID        string
        RaisedAtMs       int64
        EpisodeID        string
        FailureGen       uint64
        FailureAttention core.SessionAttention
    }

    type ActivityFeedState struct {
        Initialized           bool
        Revision              uint64
        ReadThroughSeq        uint64
        HighWaterSeq          uint64
        EvictedThroughSeq     uint64
        Entries               []ActivityFeedEntry // <= 1000 retained entries in FIFO seq order
        ImportantReadThroughs map[string]uint64   // session_id -> covered-prefix ordinal
    }

    func LoadActivityFeedState() (ActivityFeedState, error)
    func ReconcileActivityFeed(candidates []ActivityFeedCandidate, unmutedSessions map[string]struct{}, connectedSessions map[string]bool, nowMs int64) (ActivityFeedReconcileResult, error)
    func AdvanceActivityReadThrough(throughSeq uint64, nowMs int64) (ActivityReadAdvanceResult, error)

In `go/internal/wiretypes/runtime_feed.go` (dedicated delta-carrying field so unrelated `RuntimeMetadata` ticks do not resend retained entries):

    type ActivityFeed struct {
        Initialized    bool                `json:"initialized"`
        Revision       uint64              `json:"revision"`
        ReadThroughSeq uint64              `json:"read_through_seq"`
        HighWaterSeq   uint64              `json:"high_water_seq"`
        Entries        []ActivityFeedEntry `json:"entries"`
    }

In `go/internal/server/server_api_routes.go`, `go/internal/server/server_api_dashboard.go`, `go/internal/client/http_terminal.go`, and `web/src/api/client.ts`:

    POST /api/v1/activity/read
    Request JSON:  { "through_seq": 42 }
    Response JSON: { "read_through_seq": 42, "high_water_seq": 42 }

In `web/src/api/types.ts` (added optional field on `ViewerSnapshot` / delta, distinguishing initialized empty feed from legacy daemon):

    export interface ActivityFeedEntry {
      seq: number;
      kind: 'decision' | 'completion' | 'form' | 'work_complete' | 'failure';
      session_id: string;
      created_at_ms: number;
      decision_id?: string;
      completed_ordinal?: number;
      completed_at_ms?: number;
      message?: EntryMessage;
      holder_id?: string;
      request_id?: string;
      raised_at_ms?: number;
      episode_id?: string;
      failure_gen?: number;
      failure_attention?: SessionAttention;
    }

    export interface ActivityFeed {
      initialized: boolean;
      revision: number;
      read_through_seq: number;
      high_water_seq: number;
      entries: ActivityFeedEntry[];
    }

Created 2026-12-15 and completely revised 2026-12-16 against `origin/master` `db960d837f` (incorporating `a066dd5322`, `d71ee6f81e`/`db960d837f` scoped Work Complete ignore at revision 208, the two-oracle architectural audit, and user decision `dec_47ee1ddb3bb6b38b8b6e59d4871dbc77` selecting full daemon-owned Activity frontier + `?` reserved for explicit Decisions/requests + narrow "Dismiss failure").
