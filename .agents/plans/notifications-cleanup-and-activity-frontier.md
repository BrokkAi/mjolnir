# Activity-Wide Read Frontier, Decisions-Based AFK, and Legacy Notification Dismissal Cleanup

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This repository keeps its ExecPlan standard in `.agents/PLANS.md`. Maintain this document in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Mjolnir now unifies actionable items (open Decision Cards, live permission/elicitation forms, GLiDE prose questions, and Work Complete notices) inside the Decisions inbox and renders the chronological Activity stream as a bounded feed across all sessions. Three remnants of the older per-session notification system still clash with that model:

1. **Per-session read receipts vs. ephemeral Activity seen state.** Opening a single session conversation advances that session's `ViewedThroughEventOrdinal`, which immediately removes that session's Important replies from `NotificationCard.Entries` and triggers background worker pruning (`pruneReadNotifications`), pulling updates out of the Activity feed before the operator ever reads Activity. Meanwhile, each client tracks which Activity entries have been seen only in local process memory (`d.viewedActivity` in the Go terminal UI and `seen` in Web/Desktop's `activitySinceViewed.ts`), so reading Activity on Desktop does not clear unseen Activity on the terminal dashboard or phone, and restarting a client resets its unread Activity count.
2. **AFK "Waiting for you" lists diverge from Decisions.** When the operator is away (AFK), the terminal dashboard's AFK modal lists sessions whose attention rank is `AttentionLevelWaiting` (omitting Work Complete notices and relying on session attention rather than Decisions), and Electron Desktop's AFK screen lists `needs_input` rows plus countable Decision Cards (also omitting Work Complete and duplicating projection logic instead of reading the Decisions inbox).
3. **Legacy "Dismiss notification" UI controls remain.** Even though Priority Activity cards in the terminal UI already dropped inbox triage actions, "Dismiss notification" still sits at the top of the terminal session row menu, "Clear notifications" sits on the workspace row menu, `CommandIdDismissNotification` remains addressable in the command table and standby help copy, Electron Desktop's session menu still exposes "Dismiss notification", and Web Activity's `NotificationItem` still renders a collapsible `Actions -> Dismiss` button.

After this plan is implemented, a single daemon-owned, SQLite-persisted read frontier across the Activity feed governs unread Activity counts and worker `Important`-entry pruning across every connected client (TUI, Web, Desktop, and phone). Opening an individual session still updates that session's conversation read position and clears its dashboard `Unread` dot (`•`), preserving all dashboard session status glyphs, without silently erasing unread Activity updates from other views. Entering AFK displays the exact Decisions inbox session list (Decision Cards, live elicitations, GLiDE `?` questions, and Work Complete notices) under "Waiting for you" in both the terminal dashboard and Electron Desktop. All legacy "Dismiss notification" / "Clear notifications" menu and Activity-card dismissal controls are removed while preserving dashboard session statuses, Decisions-tab Dismiss buttons (for Decision Cards, GLiDE `?`, and Work Complete), session Mute / Ignore (`NotificationsIgnored`), and recovery paths for failed sessions. Tracked in GitHub issues `BrokkAi/mjolnir#2163` and `BrokkAi/mjolnir#2164`.

## Progress

- [x] (2026-12-15 22:35Z) Completed read-only reconnaissance across Go daemon/store/TUI, Web viewer, and Electron Desktop (`#2163` remnants, per-session receipts, worker pruning, AFK modals, and post-merge Waterfall Activity `60e5f0d2a9` / `0f28edd85c`).
- [x] (2026-12-15 23:30Z) Authored ExecPlan `.agents/plans/notifications-cleanup-and-activity-frontier.md`.
- [ ] Milestone 1: Daemon & SQLite Activity-wide durable read frontier, `POST /api/v1/activity/read` endpoint, and `pruneReadNotifications` decoupling.
- [ ] Milestone 2: Go TUI, Web, and Desktop adoption of the daemon Activity read frontier plus `#2164` inherited-waiting fallback fix.
- [ ] Milestone 3: AFK "Waiting for you" unification onto the Decisions projection across TUI and Desktop.
- [ ] Milestone 4: Retire legacy "Dismiss notification" / "Clear notifications" UI controls, standby help copy, and obsolete `NotificationDismissalReadThrough` wiring, then validate end-to-end.

## Surprises & Discoveries

- Observation: Upstream commit `60e5f0d2a9` (merged into `master` at `0f28edd85c`) introduced a bounded 1,000-entry FIFO Activity queue on both TUI (`go/internal/tui/priority.go:444-613`) and Web/Desktop (`web/src/stores/activitySinceViewed.ts`), with client-local in-memory seen sets (`d.viewedActivity` at `go/internal/tui/notifications_pane.go:926-960` and `seen = new Set<string>()` at `web/src/stores/activitySinceViewed.ts:51,126`). However, the daemon still filters `NotificationCard.Entries` using per-session `record.ViewedThroughEventOrdinal` (`go/internal/daemon/daemon_attention.go:1060-1067`) and prunes worker stacks from that same per-session ordinal (`daemon_attention.go:285-296`).
  Evidence: Direct source read at commit `0f28edd85c`.

- Observation: Worker `NotificationStackEntry` items are indexed by each session's own relay event ordinal (`CompletedOrdinal`), not a global sequence number (`go/internal/core/attention.go:43-60`), and worker pruning (`sessionruntime.NotificationsRead`) expects a per-session `through` ordinal (`go/internal/core/relay_snapshot_commands.go:721-730`).
  Evidence: Direct source read of `go/internal/core/attention.go` and `go/internal/core/relay_snapshot_commands.go`. A single Activity-wide frontier therefore cannot be compared numerically against per-session `CompletedOrdinal`s directly; the daemon must assign each Activity event a monotonic global Activity sequence number and map the read frontier back to each session's covered `CompletedOrdinal`s before calling `sessionruntime.NotificationsRead`.

- Observation: Web Activity already removed top-level dismiss buttons in `60e5f0d2a9`, leaving Dismiss inside a collapsible `<details><summary>Actions</summary>` on the last `NotificationItem` per session (`web/src/features/notifications/NotificationItem.tsx:265-282`, `web/src/features/notifications/NotificationsView.tsx:701,709`). Meanwhile, `desktop/src/app/SessionMenu.tsx:86-91,143` explicitly notes that the desktop session menu still exposes "Dismiss notification", and TUI exposes "Dismiss notification" on the session row menu, "Clear notifications" on the workspace row menu, `CommandIdDismissNotification` in the command table, and standby help copy (`go/internal/tui/pane_controls.go:278-321`, `go/internal/tui/actions.go:1459-1469,2370-2378`, `go/internal/tui/dashboard_standby.go:218-224`).
  Evidence: Direct source read at `0f28edd85c`.

- Observation: Pre-existing in upstream `60e5f0d2a9` (`BrokkAi/mjolnir#2164`), when a sub-agent's elicitation is shown on an ancestor, `daemon_attention.go:832-849` can mark multiple rows `SessionAttentionNeedsInput` while publishing `NotificationCard` (with the form) on only one row. `web/src/features/notifications/notificationsLogic.ts:224-229` (`hasFallbackActivity`) treats any cardless row with `row.attention === 'needs_input'` (and no visible Decision Card) as an Activity entry, inflating unseen counts and sending Desktop Send & Next to rows without an answerable form.
  Evidence: Merge review Round 5 finding tracked in `BrokkAi/mjolnir#2164`.

- Observation: `POST /sessions/{session_id}/notifications/dismiss` cannot be deleted wholesale because Decisions cards for GLiDE `?` questions (`question`, `stack`) and Work Complete notices (`work_complete`) rely on it (`go/internal/core/attention.go:159-207`, `go/internal/daemon/daemon_actions.go:93-219`, `web/src/features/notifications/FollowUpCard.tsx:16-33`).
  Evidence: Direct source read at `0f28edd85c`.

## Decision Log

- Decision: Introduce a daemon-owned, SQLite-persisted global Activity feed sequence and single durable read frontier (`activity_read_through_seq`), synced to all clients in `RuntimeMetadata` and advanced via `POST /api/v1/activity/read`, while keeping per-session `ViewedThroughEventOrdinal` / `client_read_frontiers` strictly for conversation scroll position and the dashboard's `SessionAttentionUnread` (`•`) indicator.
  Rationale: The user explicitly requested both "read frontier should be across the activity feed not per session" and "keep the session statuses in the dashboard". Keeping a global Activity sequence owned by the daemon makes unseen Activity counts durable across restarts and consistent across TUI, Web, Desktop, and phone, stops opening one session from silently erasing Activity updates, and preserves worker protocol compatibility because `pruneReadNotifications` translates `activity_read_through_seq` into per-session `sessionruntime.NotificationsRead(live, maxCoveredOrdinal)` calls without changing `mj-worker`.
  Date/Author: 2026-12-15 / Parent

- Decision: Build AFK "Waiting for you" directly from the shared Decisions projection in every client that shows an AFK screen (Go TUI `operator_away.go` reading `dashboard.priorityEntries(PriorityTabDecisions)` deduplicated by session; Electron Desktop `Away.tsx` reading `decisionSessionGroups(...)`), while keeping daemon-side AFK request deferral (`operator_away_requests` for agent questions/permissions) untouched.
  Rationale: One owner per question (`AGENTS.md`). Both surfaces will immediately reflect the exact four Decisions kinds (Decision Cards, live elicitations, GLiDE `?` questions, and Work Complete notices) in Decisions priority order, never counting unseen Activity-only items.
  Date/Author: 2026-12-15 / Parent

- Decision: Remove all legacy "Dismiss notification" and workspace "Clear notifications" UI actions across TUI, Desktop, and Web Activity `NotificationItem`, retire `CommandIdDismissNotification` and `NotificationDismissalReadThrough` (once Milestone 1 decouples Important clearing from `read_through`), and retain `POST /sessions/{id}/notifications/dismiss` for Decisions (`question`, `stack`, `work_complete`) plus Mute/Ignore (`NotificationsIgnored`) and explicit failure resolution.
  Rationale: Once Activity has a durable feed-wide read frontier and Decisions owns dismissing actionable cards (`question`, `stack`, `work_complete`, and `respond-decision` dismiss for Decision Cards), session-level "Dismiss notification" is redundant and confusing. Keeping a clear resolution path for failed/unreachable sessions (`failure` dismissal on failed Activity entries or retry/destroy actions) ensures users are never left stuck on a dead session row.
  Date/Author: 2026-12-15 / Parent

- Decision: Fold `BrokkAi/mjolnir#2164` (inherited child-elicitation waiting rows emitting cardless fallback Activity entries in `web/src/features/notifications/notificationsLogic.ts:224-229`) into Milestone 2 alongside the Web Activity frontier migration.
  Rationale: Both touch `projectActivity` / `hasFallbackActivity` and the Activity unseen count in the same files (`notificationsLogic.ts` and `activitySinceViewed.ts`), avoiding two sequential passes over the same tests.
  Date/Author: 2026-12-15 / Parent

## Outcomes & Retrospective

Plan authored and committed on `master` after `0f28edd85c` landed; ready for Milestone 1 implementation. Update this section as each milestone completes and verify every acceptance criterion against live builds and tests.

## Context and Orientation

Mjolnir is a Go control-plane daemon (`go/cmd/mj`, `go/internal/daemon`, `go/internal/store`, `go/internal/server`, `go/internal/wiretypes`) paired with per-session data-plane workers (`go/cmd/mj-worker`, `go/internal/worker`) and three user interfaces: the Go terminal dashboard (`go/internal/tui`, `go/internal/cli`), the React Web viewer (`web/src`, embedded into `go/internal/server/data/web/dist`), and the Electron Desktop app (`desktop/src`, which mounts the Web viewer's Priority and conversation views inside native chrome).

Important terms used in this plan:

- **Activity feed**: The chronological stream of notable events across all sessions (open Decision Cards, live elicitation forms, GLiDE `Important` and `NeedsInput` completions, Work Complete notices, failed/unreachable session alerts, and launch failures), capped at 1,000 retained entries per view. Today, TUI constructs it in `go/internal/tui/priority.go:444-613` (`activityQueue`) and Web/Desktop constructs it in `web/src/features/notifications/notificationsLogic.ts:235-366` (`projectActivity` + `retainActivity`) and `web/src/stores/activitySinceViewed.ts`.
- **Decisions inbox**: The actionable queue of items waiting for a human response or follow-up: open visible Decision Cards (`propose_decision`), live permission/elicitation forms, GLiDE prose questions (`NeedsInput` without a form), and Work Complete notices. TUI computes it in `go/internal/tui/priority.go:674-775` and Web/Desktop computes it in `web/src/features/notifications/notificationsLogic.ts:381-536` (`decisionSessionGroups` + `flattenDecisionGroups`).
- **NotificationStack and worker pruning**: Workers on protocol >= 64 maintain a per-session `NotificationStack` of unread `Important` and `NeedsInput` turn completions keyed by that session's relay event ordinal `CompletedOrdinal` (`go/internal/core/attention.go:43-60`). The daemon background task `pruneReadNotifications` (`go/internal/daemon/daemon_attention.go:200-373`) sends `sessionruntime.NotificationsRead(live, through)` to workers so they delete `Important` entries at or below `through` (`go/internal/core/relay_snapshot_commands.go:721-730`). `NeedsInput` entries are never pruned by `NotificationsRead`; they clear only on user reply or explicit question/stack dismissal.
- **Per-session read receipt (`ViewedThroughEventOrdinal`)**: Stored per session in SQLite `sessions.viewed_through_event_ordinal` (`go/internal/store/data/database/baseline.sql:821-822`) and per client in `client_read_frontiers` (`go/internal/store/database_client_state.go:175-238`). Advanced whenever a user scrolls or opens a conversation (`POST /api/v1/conversations/{session_id}/read` at `go/internal/server/server_handlers.go:1216-1244`, `POST /api/v1/sessions/{session_id}/read-receipt` at `go/internal/server/server_api_workspaces.go:267-284`, and Web `web/src/features/conversation/useConversationScroll.ts:349`). Currently drives BOTH `SessionAttentionUnread` (`•`) at `go/internal/daemon/daemon_attention.go:375-386,851-856` AND `NotificationCard.Entries` filtering / `pruneReadNotifications` at `daemon_attention.go:285-296,780-788,1060-1074`.
- **Operator away (AFK)**: Durable daemon state `core.OperatorPresence{Away, Revision}` in SQLite table `operator_away` (`go/internal/store/database_operator_away.go:161-344`). While away, the daemon defers new questions/permissions once so agents can continue. TUI renders the AFK modal in `go/internal/tui/operator_away.go:211-303`; Desktop renders the full-window AFK overlay in `desktop/src/app/Away.tsx:29-101`; Web renders an AFK toggle and banner in `web/src/features/notifications/NotificationsView.tsx:467-497`.
- **Notification dismissal variants (`core.NotificationDismissal`)**: Sealed union in `go/internal/core/attention.go:159-207` handled by `POST /sessions/{session_id}/notifications/dismiss` (`go/internal/server/server_api_dashboard.go:464-500`) and `daemon_actions.go:93-219`, with five variants: `question`, `stack`, `work_complete` (all used by Decisions), `read_through` (legacy Important clearing), and `failure` (failed/unreachable clearing).

Key files touched across the four milestones:

- Storage & schema: `go/internal/store/database_schema.go`, `go/internal/store/database.go`, new `go/internal/store/database_activity_frontier.go` (+ tests).
- Core & wire types: `go/internal/core/attention.go`, `go/internal/wiretypes/runtime_feed.go`, `go/internal/wiretypes/runtime_metadata_equal.go`.
- Daemon & HTTP API: `go/internal/daemon/daemon_attention.go`, `go/internal/daemon/daemon_feed.go`, `go/internal/daemon/daemon_actions.go`, `go/internal/daemon/daemon_process_run.go`, `go/internal/daemon/server_runtime_api.go`, `go/internal/daemon/server_runtime_snapshot.go`, `go/internal/server/server_api_routes.go`, `go/internal/server/server_api_dashboard.go`, `go/internal/server/server_handlers.go`, `go/internal/client/http_dashboard.go`.
- Go TUI: `go/internal/tui/priority.go`, `go/internal/tui/notifications_pane.go`, `go/internal/tui/priority_view.go`, `go/internal/tui/operator_away.go`, `go/internal/tui/pane_controls.go`, `go/internal/tui/actions.go`, `go/internal/tui/dashboard_standby.go`, `go/internal/cli/dashboard_actions.go`, plus TUI tests and golden fixtures.
- Web & Desktop: `web/src/api/types.ts`, `web/src/api/client.ts`, `web/src/stores/useSessionStore.ts`, `web/src/stores/activitySinceViewed.ts`, `web/src/features/notifications/notificationsLogic.ts`, `web/src/features/notifications/NotificationsView.tsx`, `web/src/features/notifications/NotificationItem.tsx`, `desktop/src/app/Away.tsx`, `desktop/src/app/SessionMenu.tsx`, plus tests, l10n catalogs, and rebuilt `go/internal/server/data/web/dist`.

## Plan of Work

### Milestone 1: Daemon & SQLite Activity-Wide Read Frontier

Goal: Make the daemon the single durable owner of Activity event ordering and the single Activity-wide read frontier (`activity_read_through_seq`), and decouple `NotificationCard` Important entries and `pruneReadNotifications` from per-session `ViewedThroughEventOrdinal`.

Start by adding a forward SQLite migration (next sequential schema revision after `workCompleteRevision = 205`, strictly following `.agents/docs/schema-migrations.md` with no enum `CHECK` constraints) in `go/internal/store/database_schema.go` and a new file `go/internal/store/database_activity_frontier.go`. Create two small tables: `activity_events(seq INTEGER PRIMARY KEY AUTOINCREMENT, event_key TEXT NOT NULL UNIQUE, session_id TEXT, completed_ordinal INTEGER, created_at_ms INTEGER NOT NULL)` (bounded/pruned in SQLite to retain the newest 1,000 active keys plus high-water `seq` via `sqlite_sequence`) and a singleton row table `activity_read_frontier(id INTEGER PRIMARY KEY CHECK (id = 1), read_through_seq INTEGER NOT NULL, updated_at_ms INTEGER NOT NULL)`. Seed `read_through_seq = 0` on migration; on first daemon startup after migration, record existing already-idle historical Important entries and initialize `read_through_seq` to the highest backfilled `seq` only if `updated_at_ms == 0` so upgrading users are not flooded by stale pre-upgrade notifications while any newly arriving post-upgrade event gets a strictly higher `seq`.

Add a supervised daemon follower loop `runActivityFrontierTracker` in `go/internal/daemon/` (modeled on `runWorkCompleteTracker` in `daemon_work_complete.go`, participating in upgrade admission `core.UpgradeActivityUnlessDraining` during SQLite writes and shutting down cleanly with `daemon_process_run.go`). Whenever `RuntimeProjection` advances, derive the deterministic set of active Activity event keys matching the existing Activity identity grammar (`decision:<decision_id>`, `completion:<session_id>:<completed_ordinal>`, `form:<session_id>:<holder>:<request_id>:<raised_at_ms>`, `work_complete:<session_id>:<episode_id>`, `failure:<session_id>:<generation>:<attention>`, `launch-failure:<id>`). For any newly observed active key not yet in `activity_events`, atomically insert it in one immediate SQLite transaction to assign its monotonic `seq` (ordering simultaneous arrivals with the same tie-breaker used in `activityHistoricalOrder` / `compareActivity`), storing `(session_id, completed_ordinal)` for `completion:` entries. Prune `activity_events` rows whose keys are no longer active and whose `seq <= read_through_seq` (keeping the table small and bounded).

Publish `ActivityReadThroughSeq uint64` and `ActivityEventSeqs map[string]uint64` (for currently active keys, or include `ActivitySeq` on each published item / delta map) in `wiretypes.RuntimeMetadata` (`go/internal/wiretypes/runtime_feed.go` and `runtime_metadata_equal.go`) and expose `ActivityReadThroughSeq` and `ActivityEventSeqs` in the viewer runtime snapshot (`go/internal/daemon/server_runtime_snapshot.go`). Add a single monotonic mutation endpoint `POST /api/v1/activity/read` taking `{ "through_seq": <uint64> }` (clamped in SQLite to `max(read_through_seq, min(through_seq, max_assigned_seq))`) in `go/internal/server/server_api_routes.go`, `go/internal/server/server_api_dashboard.go`, `go/internal/daemon/server_runtime_api.go`, and `go/internal/client/http_dashboard.go`.

Now decouple `NotificationCard` Important entries and `pruneReadNotifications` in `go/internal/daemon/daemon_attention.go`:

- Keep `unreadFrontier` (`daemon_attention.go:375-386`) and `SessionAttentionUnread` (`daemon_attention.go:851-856`) driven by per-session `record.ViewedThroughEventOrdinal`, so opening a session continues clearing its dashboard `•` unread dot without affecting Activity.
- In `notificationCard` (`daemon_attention.go:1060-1074`) and legacy Important check (`daemon_attention.go:780-788`), stop filtering `NotificationKindImportant` stack entries out using `record.ViewedThroughEventOrdinal`. Instead, keep `Important` entries visible in `NotificationCard.Entries` until the worker prunes them (or their assigned Activity `seq <= read_through_seq` for `SessionAttentionImportant` dashboard status — so reading Activity clears both the unseen Activity count and the `!` Important badge, whereas opening a single session only clears `•` Unread).
- In `pruneReadNotifications` (`daemon_attention.go:285-296`), compute each session's `prunableThrough` ordinal as the maximum `completed_ordinal` among that session's `Important` rows in `activity_events` whose `seq <= activity_read_through_seq` (instead of reading `record.ViewedThroughEventOrdinal`), then call the existing `sessionruntime.NotificationsRead(live, prunableThrough)` helper unchanged.

Verify Milestone 1 by writing store tests (`database_activity_frontier_test.go`) covering migration idempotence, monotonic `seq` assignment, monotonic `AdvanceActivityReadThrough`, pruning, and restart survival, plus daemon tests (`daemon_attention_test.go` / `daemon_activity_frontier_test.go`) proving that: (a) calling `MarkConversationRead` on session A clears session A's `Unread` dot without removing session A's Important entry from `NotificationCard.Entries` or sending `NotificationsRead` to session A's worker; and (b) calling `POST /api/v1/activity/read` with the current `max_seq` clears unread Activity across all sessions and triggers `NotificationsRead` for every session whose Important entries have `seq <= through_seq`.

### Milestone 2: Client Adoption (Go TUI, Web, Desktop) and `#2164` Inherited-Waiting Fix

Goal: Replace client-local in-memory Activity `seen` sets with the daemon-published `ActivityReadThroughSeq` across Go TUI, Web, and Electron Desktop, and fix `#2164` so inherited child-elicitation waiting rows do not fabricate fallback Activity entries.

In Go TUI (`go/internal/tui/notifications_pane.go`, `priority.go`, `priority_view.go`, `ingest.go`, and `go/internal/cli/dashboard_actions.go`):

- Replace `d.viewedActivity` (`notifications_pane.go:926-960`) with the daemon-published `ActivityReadThroughSeq` and `ActivityEventSeqs`. Count an entry in `d.activity.events` as unseen if and only if its daemon-assigned `seq > ActivityReadThroughSeq` (treating an event that has not yet been stamped with a `seq` in the first frame as pending/unseen only once stamped, or using `ActivityEventSeqs` directly as the order key so TUI and Web agree on exact FIFO order).
- When `d.ViewingPriority() && d.PriorityTab() == PriorityTabActivity` renders visible Activity entries (or advances scroll past them), emit a coalesced async `DashboardActionAdvanceActivityRead{ThroughSeq: maxVisibleSeq}` dispatched through `go/internal/cli/dashboard_actions.go` -> `POST /api/v1/activity/read`, updating an optimistic local floor so rapid frames never re-fire duplicate requests.
- Keep `d.reconcileActivity()` cap at 1,000 entries and preserve mute/unmute suppression (unmuting a session must not retro-expose historical pre-unmute events).

In Web and Desktop (`web/src/api/types.ts`, `web/src/api/client.ts`, `web/src/stores/useSessionStore.ts`, `web/src/stores/activitySinceViewed.ts`, `web/src/features/notifications/notificationsLogic.ts`):

- Add `activity_read_through_seq` and `activity_event_seqs` to `ViewerMetadata` in `web/src/api/types.ts` and add `markActivityRead(throughSeq: number)` to `web/src/api/client.ts`.
- In `web/src/stores/activitySinceViewed.ts`, replace the local `seen = new Set<string>()` with `session.meta.activity_read_through_seq` and `session.meta.activity_event_seqs` (preserving a monotonic optimistic local floor `optimisticReadThroughSeq` while `markActivityRead` is in flight so the badge drops immediately when viewing Activity with `document.visibilityState === 'visible'`, and resetting only on `signed_out`). When `viewing && document.visibilityState === 'visible'` and the highest retained entry `seq` exceeds `Math.max(serverReadThrough, optimisticReadThrough)`, call `markActivityRead(maxSeq)` in the background.
- Fix `BrokkAi/mjolnir#2164` in `web/src/features/notifications/notificationsLogic.ts:224-229` (`hasFallbackActivity`) and `inboxItems` (`:144-170`): check why a cardless row has `row.attention === 'needs_input'`. An inherited waiting row for a child's elicitation has `notification_card == null`, no visible Decision Card, and no standalone question payload (`!row.question_message && !row.notification_dismissal`). Require explicit standalone question ownership (or publish a boolean `owns_waiting_question` / avoid cardless `needs_input` fallback whenever `row.notification_card == null` on stack-capable daemons once `daemon_attention.go` owns all waiting questions) and add a unit test in `web/src/features/notifications/__tests__/notifications.test.tsx` proving that an ancestor with inherited `needs_input` and `notification_card: null` emits zero Activity entries and is skipped by Desktop Send & Next.

Verify Milestone 2 by running focused TUI (`go/scripts/go-dev test ./internal/tui -run 'TestPriority|TestActivity'`) and Web (`npm --prefix web test -- src/stores/__tests__/activitySinceViewed.test.tsx src/features/notifications/__tests__/notifications.test.tsx`) tests showing that: (a) advancing `activity_read_through_seq` from one client immediately zeros the unseen Activity count on another client and persists across client restart; and (b) inherited child-elicitation waiting rows do not inflate Activity counts.

### Milestone 3: AFK "Waiting for You" Unification onto Decisions

Goal: Ensure every AFK screen displays the Decisions inbox set (Decision Cards, live elicitations, GLiDE `?` questions, and Work Complete notices) under "Waiting for you", never unseen Activity sessions.

In Go TUI (`go/internal/tui/operator_away.go:255-291`):

- Replace the `dashboard.AttentionQueue()` loop filtering `AttentionLevelWaiting` with a walk over `dashboard.priorityEntries(PriorityTabDecisions)` (remembering that `buildPriorityEntries(PriorityTabDecisions)` returns entries reversed with the top-priority item last, so iterate backwards from `len(entries)-1` down to `0`, deduplicating by `entry.sessionID` while keeping session records from `dashboard.state.Get().Sessions.GetShared(entry.sessionID)`).
- Keep the existing layout, 5-item cap with `"  and %d more"`, and `"No sessions are waiting for you."` empty copy; update any TUI AFK tests and `go/internal/tui/testdata/tests/golden/operator-away-dialog.txt` if needed.

In Electron Desktop (`desktop/src/app/Away.tsx:29-39`):

- Replace `useWaiting()`'s manual `row.attention === 'needs_input' || ids.has(row.id)` filter with the shared Decisions projection already imported by `desktop/src/app/Chrome.tsx`: call `decisionSessionGroups(visibleDecisionCards(cards, byId), byId, all.filter(hasLiveElicitation), accepted, acceptedWork)`, deduplicate by `group.sessionId` (preserving the Decisions-first ordering so open decisions/questions precede Work Complete notices), and return the ordered `SessionRow[]`.
- Add a focused test in `desktop/test/` verifying that a session with an open Work Complete notice appears in AFK "Waiting for you", a session with an open Decision Card or GLiDE `?` appears ahead of it, and a session with only an unread Important Activity update does NOT appear.

Verify Web (`web/src/features/notifications/NotificationsView.tsx:460-525`): confirm the Web AFK banner shows no unseen-Activity waiting tally (after `60e5f0d2a9` it already renders only `Activity (%d)` and `Decisions (%d)` tabs separately).

### Milestone 4: Retire Legacy "Dismiss Notification" Controls and Obsolete `read_through` Plumbing

Goal: Remove all remaining legacy "Dismiss notification" / "Clear notifications" controls across TUI, Desktop, and Web Activity without breaking dashboard session statuses, Decisions dismissals, Mute/Ignore, or failed-session recovery.

1. **Go TUI (`go/internal/tui/pane_controls.go`, `actions.go`, `dashboard_standby.go`, `go/internal/cli/dashboard_actions.go`):**
   - In `beginSessionRowMenu` (`pane_controls.go:274-296`), remove the `"Dismiss notification"` menu entry. Keep `"Open sub-agent question"` conditionally when `d.waitingChildOf(sessionID)` is true (alongside `"Copy session ID"` and `"New session with these settings"`).
   - In `beginWorkspaceRowMenu` (`pane_controls.go:298-321`), remove `"Clear notifications"`, `dismissibleSessionsIn`, and `PaneOperationClearWorkspaceNotifications` (if no workspace-row menu items remain, avoid opening an empty workspace context menu).
   - Remove `CommandIdDismissNotification` from the command table and dispatcher in `go/internal/tui/actions.go:1459-1469,2370-2378` (keeping `CommandIdNotificationClear` intact for Decisions-tab Dismiss on Decision Cards, GLiDE `?`, and Work Complete!).
   - Update standby help copy in `go/internal/tui/dashboard_standby.go:218-224` so it no longer instructs users to run `"Dismiss notification"`.
   - Remove dead workspace-clear action dispatch plumbing in `go/internal/cli/dashboard_actions.go` if nothing else calls it, while keeping single-session `DismissNotification` for Decisions-tab dismissals (`question`, `stack`, `work_complete`).
2. **Electron Desktop (`desktop/src/app/SessionMenu.tsx`):**
   - Remove the `dismissalTarget` helper and the `{ id: 'dismiss', label: t('Dismiss notification'), ... }` menu item (`SessionMenu.tsx:84-91,113,143`). Keep `"Ignore notifications"` / `"Stop ignoring notifications"` (`:145-150`) and all other lifecycle actions intact.
3. **Web Activity (`web/src/features/notifications/NotificationItem.tsx`, `NotificationsView.tsx`):**
   - Remove the `showDismiss` prop and Dismiss button from `NotificationItem` (`NotificationItem.tsx:155,158,172-183,275-282`) and stop computing `lastNotification` / passing `onDismiss` for ordinary Activity entries in `NotificationsView.tsx:295-302,701-715`, EXCEPT preserve a clear resolution action (e.g., `Dismiss failure` or `Retry / Open session`) for `part === 'fallback'` failed/unreachable session alerts if the user has no other way to clear a stuck `Failed` row without destroying the session. Document and test that behavior explicitly so users are never left stuck (`AGENTS.md`).
   - Keep `FollowUpCard.tsx` (`question` and `work_complete` Dismiss in Decisions) and `DecisionCardItem.tsx` (Decision Card Dismiss in Decisions) completely untouched.
4. **Backend cleanup (`go/internal/core/attention.go`, `go/internal/daemon/daemon_attention.go`, `go/internal/daemon/daemon_actions.go`):**
   - Stop emitting `core.NotificationDismissalReadThrough` targets in `daemon_attention.go:1072-1074` (and legacy `dismissal()` helper for `Important`/`Unread`). Keep decoding `read_through` gracefully in `core/attention.go` / `daemon_actions.go` (returning a clean no-op or compatibility receipt) for one release cycle if older connected clients could still submit it during an upgrade handoff, then note its deprecation clearly.
   - Regenerate localization catalogs (`npm --prefix web run l10n:update && npm --prefix web run l10n`), rebuild the embedded web bundle (`npm --prefix web run build`), and update affected TUI/Web/Desktop tests and goldens.

## Concrete Steps

All commands run from the repository root (`/home/jonathan/Projects/mjolnir/.mj/clones/<session-id>` or your clone root).

1. After implementing Milestone 1, run focused store and daemon tests:

       go/scripts/go-dev test ./internal/store -run 'TestActivity|TestMigration' -timeout 5m
       go/scripts/go-dev test ./internal/daemon -run 'TestActivityFrontier|TestAttention|TestPruneRead|TestDismissNotification' -timeout 5m

2. After implementing Milestone 2 and Milestone 3, run focused TUI, Web, and Desktop checks:

       go/scripts/go-dev test ./internal/tui -run 'TestPriority|TestActivity|TestOperatorAway|TestAway' -timeout 5m
       npm --prefix web test -- src/stores/__tests__/activitySinceViewed.test.tsx src/features/notifications/__tests__/notifications.test.tsx src/features/notifications/__tests__/priority.test.tsx
       npm --prefix web run typecheck
       npm --prefix desktop run typecheck
       npm --prefix desktop test

3. After implementing Milestone 4, update web l10n and rebuild the embedded bundle:

       npm --prefix web run l10n
       npm --prefix web run build

4. Run full pre-push validation (lint, binary build, Go suites, full Web and Desktop suites):

       (cd go && mise exec -- golangci-lint run ./...)
       go/scripts/build.sh
       go/bin/mj --version && go/bin/mj-worker --version
       go/scripts/go-dev test ./internal/core ./internal/wiretypes ./internal/store ./internal/server ./internal/client ./internal/tui -timeout 10m
       go/scripts/go-dev test ./internal/daemon -run 'TestActivityFrontier|TestWorkComplete|TestAttention|TestVerdict|TestDismissNotification|TestDecision' -timeout 10m
       npm --prefix web test
       npm --prefix desktop test

## Validation and Acceptance

The implementation is accepted when all of the following observable behaviors hold and are backed by automated tests:

1. **Activity-wide durable frontier across clients and restarts:** With two sessions A and B each producing an `Important` update, opening session A's conversation clears session A's dashboard `•` unread dot, while BOTH updates remain in Activity with `Activity (2)` unseen. Opening Priority -> Activity on client 1 advances `activity_read_through_seq` via `POST /api/v1/activity/read`, immediately dropping `Activity (0)` on both client 1 and client 2, surviving a restart of either client or the daemon, and triggering `sessionruntime.NotificationsRead` on both workers A and B.
2. **AFK "Waiting for you" equals Decisions:** With session A having an open Decision Card, session B having a Work Complete notice, and session C having only an unseen `Important` Activity update, toggling AFK lists sessions A and B (with A ahead of B) under "Waiting for you" in both Go TUI (`operator_away.go`) and Electron Desktop (`Away.tsx`), and excludes session C.
3. **Legacy "Dismiss notification" retired cleanly:** Opening the session row menu in Go TUI or Electron Desktop shows no "Dismiss notification" item (while retaining "Open sub-agent question" in TUI when a child waits and "Ignore notifications" / "Mute" on all surfaces); opening the TUI workspace row menu shows no "Clear notifications"; Web Activity `NotificationItem` shows no generic Dismiss button for ordinary updates; Decisions-tab Dismiss continues working for Decision Cards, GLiDE `?` questions (still logging `question-dismissed`), and Work Complete notices; dashboard `?`, `!`, `•`, and failed/unreachable status glyphs remain intact; and inherited child-elicitation waiting rows emit zero phantom Activity fallback entries (`#2164`).
4. **Full validation passes cleanly:** `golangci-lint` reports 0 issues, `go/scripts/build.sh` succeeds, and all Go, Web, and Desktop tests and typechecks pass.

## Idempotence and Recovery

- The SQLite schema migration (revision 206) is strictly forward-only and idempotent across repeated daemon restarts. If `runActivityFrontierTracker` restarts mid-reconciliation, `INSERT OR IGNORE` on `activity_events(event_key)` guarantees every event receives at most one stable `seq` and `max(read_through_seq, ?)` guarantees the read frontier is monotonic.
- Re-running `POST /api/v1/activity/read` with an older or equal `through_seq` is a safe no-op returning the current frontier.
- If a test golden changes intentionally during Milestone 3 or Milestone 4 (such as `operator-away-dialog.txt` or session menu goldens), inspect the exact diff before updating so unintended rendering regressions are never masked.

## Artifacts and Notes

- Pre-merge reconnaissance inventories preserved for reference:
  - `.mj/agents/0b01d55217cb8c5522a6498c8164d4b9/remnants.md` (old notification surfaces and `NotificationDismissal` variants)
  - `.mj/agents/885a54f6ac5693fc16df12d336401b84/plan-recon.md` (per-session receipts, worker pruning, AFK dialogs)
- Tracking issues:
  - `BrokkAi/mjolnir#2163`: Activity-wide read frontier, AFK Decisions alignment, and legacy "Dismiss notification" cleanup.
  - `BrokkAi/mjolnir#2164`: Pre-existing Web Activity fallback for inherited child-elicitation `needs_input` rows.

## Interfaces and Dependencies

In `go/internal/store/database_activity_frontier.go`:

    type ActivityEventRow struct {
        Seq              uint64
        EventKey         string
        SessionID        string
        CompletedOrdinal uint64
        CreatedAtMs      int64
    }

    type ActivityFrontierState struct {
        ReadThroughSeq uint64
        ActiveSeqs     map[string]uint64
    }

    func (db *Database) SyncActivityEvents(active []ActivityEventRow, nowMs int64) (ActivityFrontierState, error)
    func (db *Database) AdvanceActivityReadThrough(throughSeq uint64, nowMs int64) (uint64, error)
    func (db *Database) PrunableImportantOrdinals() (map[string]uint64, error)

In `go/internal/wiretypes/runtime_feed.go` (added fields on `RuntimeMetadata`):

    ActivityReadThroughSeq uint64            `json:"activity_read_through_seq,omitempty"`
    ActivityEventSeqs      map[string]uint64 `json:"activity_event_seqs,omitempty"`

In `go/internal/server/server_api_routes.go` and `go/internal/server/server_api_dashboard.go`:

    POST /api/v1/activity/read
    Request JSON:  { "through_seq": 42 }
    Response JSON: { "read_through_seq": 42 }

In `web/src/api/types.ts` (added fields on `ViewerMetadata`) and `web/src/api/client.ts`:

    activity_read_through_seq?: number;
    activity_event_seqs?: Record<string, number>;

    export async function markActivityRead(throughSeq: number): Promise<{ read_through_seq: number }>;

Created 2026-12-15 to plan the Activity-wide durable read frontier, AFK Decisions alignment, `#2164` inherited-waiting fallback fix, and retirement of legacy "Dismiss notification" remnants (`BrokkAi/mjolnir#2163`).
