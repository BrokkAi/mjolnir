# Eliminate Web UI Slowness and Load Stopped Sessions on Demand

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan is maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

Users with large Mjolnir histories (for example, ~16,000 stored sessions across suspended primaries and stopped subagents/reviewers in a multi-gigabyte SQLite store) currently experience an unusable web UI where page loads stall for seconds, active browsing freezes under event-loop saturation, long streaming replies bog down the browser, and even sending a message hangs for seconds.

After this work lands, the browser and desktop apps hold only live sessions (plus the tiny handful of stopped sessions with active operations, open decision cards, pending elicitations, or unsettled attention) in their real-time state. Suspended sessions and historical subagent/reviewer rows load on demand from a paginated server endpoint, and opening any stopped session by URL or after a live-to-stopped transition hydrates that single session into a bounded on-demand cache without polluting live state. In addition, runtime deltas stop cloning unchanged maps or running four redundant full-session attention scans, streaming Markdown parses completed blocks once instead of re-parsing the entire growing reply every 100 milliseconds, prompt submission no longer blocks behind slow SQLite writes on the global writer, and server snapshot/reconnect encoding drops redundant full-session JSON round-trips.

You can observe the improvement both by opening the web viewer against a large store (instant load, instant typing/sending, smooth streaming, and paginated on-demand Resume and Sub-agents lists) and by running the Vitest, desktop, Go unit/integration tests, and synthetic 16,000-session / 20 KB streaming benchmarks documented below.

## Progress

- [x] (2026-12-10 20:54Z) Completed end-to-end performance audit, 16k-session baseline benchmarks (Go wire + Vitest frontend + streaming Markdown), and consumer reconnaissance across Go server/daemon/store, `web/src/`, and `desktop/src/`.
- [x] (2026-12-10 20:55Z) Authored initial ExecPlan in `.agents/plans/web-ui-performance-and-ondemand-sessions.md`.
- [x] (2026-12-10 21:05Z) Milestone 1: Scoped browser snapshot/SSE feed to live + exceptional sessions with incremental `O(delta)` `browserFeedScope`, direct intern-key hashing, metadata caching, and paginated `GET /api/v1/viewer/sessions`.
- [x] (2026-12-10 21:03Z) Milestone 2: Reused the persistent writer connection in `database_prompts.go` and decoupled prompt submission from SQLite write latency via non-blocking writer-owned prompt-history queueing (`EnqueueUserPrompt`, `FlushUserPrompts`, atomic shutdown close-on-empty drain).
- [x] (2026-12-10 21:14Z) Milestone 3: Updated `web/` and `desktop/` for on-demand stopped/suspended/child sessions (`onDemandSessionsById` + `selectSessionRow`), incremental `useSessionStore` state and `O(1)` `useAttentionCount`, render/reflow guards, and `O(L)` block-split streaming Markdown.
- [ ] Milestone 4: Rebuilt `go/internal/server/data/web/dist`, validated Go (`store`, `server`, `daemon`), web (384 Vitest tests, typecheck, l10n), and desktop (10/10) suites plus post-fix benchmarks; remaining: final Round 22 review and push to `origin/master`.

## Surprises & Discoveries

- Observation: `desktop/src/app/` directly imports `useSessionStore` from `web/src/stores/useSessionStore.ts`, and `desktop/src/app/Pages.tsx` mounts the same `ResumeView` / `SuspendedSessions` component as the web viewer.
  Evidence: `desktop/src/app/Sidebar.tsx`, `SidePanel.tsx`, `Conversation.tsx`, `SessionMenu.tsx`, `Chrome.tsx`, `Pages.tsx`, `App.tsx`, `Away.tsx`, and `TerminalDrawer.tsx` all subscribe to `useSessionStore`; `Sidebar.tsx:28,74` already defaults its `Suspended` group to folded (`collapsed`).

- Observation: Internal daemon and public API handlers (`server_api_sessions.go`, `server_api_subagents.go`, `server_api_turns.go`, `server_validation.go`, and `server_handlers.go:sessionRow`) rely on `state.snapshotRx` and `state.browser.Views(nil)` holding all sessions, including stopped ones.
  Evidence: `sessionRow` (`GET /api/v1/sessions/{session_id}/row`) reads `state.browser.Views(nil).Current.Sessions.Get(sessionID)` (`go/internal/server/server_handlers.go:161-173`). Filtering inside `daemon`'s `runtimeHistory` or `snapshotRx` would break `/row` and validation on stopped sessions; filtering belongs at the browser wire/feed boundary (`server_viewer_wire.go` and `server_viewer_feed.go`).

- Observation: The TUI already solved the same 16,000-session problem in `go/internal/wiretypes/runtime_feed.go:461-494`, excluding stopped top-level sessions and both stopped and parked subagents unless they carry unsettled attention, an active operation/move, or an open decision card.
  Evidence: `scopeSelection.keeps` checks `live` (`State != Stopped` for top-level; `State != Stopped && State != Parked` for subagents) plus `notification || operation || decision`.

- Observation: At 16,000 sessions (100 live detail + 15,900 summary), server `wireSnapshot` takes 1,757 ms (530 MB allocs, 19.1 MB raw JSON) and `internedKeysFromSessions` runs `WireRowOf` across all 16,000 rows a second time on every SSE connect/reconnect for another 1,622 ms (425 MB allocs). Meanwhile, steady-state `viewerFeed.delta` preserves persistent-map sharing and takes 0.47 ms for 1 changed row.
  Evidence: Benchmark runs against `go/internal/server` at HEAD `cdf1f96c2` on Threadripper PRO 9985WX.

- Observation: In the browser at 16,000 sessions, a single SSE runtime delta takes ~17–31 ms median (31–50 ms p95) of pure JS on a Threadripper PRO before React reconciliation or DOM layout: 7.3 ms in `applyFrame` (6.9 ms even for 0 changed rows), 9.7 ms (22.3 ms p95) across four simultaneously mounted `useAttentionCount()` calls, 10.6 ms in `DashboardView` or 7.1 ms in `NotificationsView` (plus synchronous `getBoundingClientRect()` reflow in `useLayoutEffect`), and 3.4 ms in `pruneElicitationSubmissionsForSessions`. Streaming a 20 KB Markdown reply over 100 ticks takes 1,911 ms cumulative (37 ms median / 46 ms p95 per tick) due to full-message re-parsing.
  Evidence: Vitest benchmarks on Node v24.15.0 at HEAD `cdf1f96c2`.

- Observation: `store.RecordUserPrompt` ignores the persistent `*Connection` passed into its `submitDatabaseWrite` callback and opens two fresh SQLite connections (`openReader` + `open`) on every prompt, while `submitHumanPrompt` and `server_runtime_actions.go:recordUserPrompt` synchronously block waiting for the global single-threaded SQLite writer before calling `handle.Submit`.
  Evidence: `go/internal/store/database_prompts.go:26-76`, `go/internal/daemon/daemon_state.go:1597-1611`, `go/internal/daemon/server_runtime_actions.go:81-95`.

- Observation: `TestAnInterruptDuringTheHistoryWriteWithdrawsAReadySessionsPrompt` (`go/internal/server/server_api_prompts_test.go:304-334`) injects a `recordGate` into `FakeBackend.RecordUserPrompt` to verify that interrupting during a held prompt withdraws it. Keeping `server_api_turns.go`'s held-prompt hook intact while making the production daemon backend call non-blocking `store.EnqueueUserPrompt` preserves this invariant and test without change.

## Decision Log

- Decision: Filter stopped sessions at the Go browser wire/feed boundary (`server_viewer_wire.go` and `server_viewer_feed.go`) rather than inside `snapshotRx` or daemon `runtimeHistory`.
  Rationale: Preserves 100% compatibility with internal API handlers (`readSessionRow`, `server_validation.go`, `server_api_sessions.go`, `server_api_subagents.go`, `server_api_turns.go`) while eliminating ~99% of serialized rows from `/api/v1/snapshot`, `/api/v1/viewer/events?format=changes`, `internedKeysFromSessions`, and browser/desktop memory. Scanning 16,000 Go `*ViewerSession` pointers to evaluate the filter predicate takes well under 1 millisecond, compared to 1,757 milliseconds for serializing them.
  Date/Author: 2026-12-10 / Parent orchestrator

- Decision: Define one shared browser-feed membership predicate `browserFeedIncluded(session, openDecisionSessions)` that keeps active/live sessions, transitioning/in-operation/move-recovery sessions, sessions with open decision cards, sessions with pending elicitations, sessions with active unsettled notifications (`NotificationCard != nil`, or `Verdict.NeedsPerson && !NotificationsIgnored` with `Attention` in `{needs_input, important, failed, unreachable}`), and elicitation/notification form holders (`FormHolder`), while excluding stopped (`State == "suspended"`, `"lost"`, `"destroyed_with_data_loss"`) sessions and parked subagents (`SubagentParentID != nil && State == "parked"`) that do not meet those exceptional criteria.
  Rationale: Matches the TUI's `scopeSelection.keeps` semantics in `go/internal/wiretypes/runtime_feed.go:461-494`, guarantees Priority/Notifications/Decision Cards/Elicitations never lose an item that needs the user, and keeps thousands of suspended top-level sessions and stopped/parked subagents out of live browser state.
  Date/Author: 2026-12-10 / Parent orchestrator

- Decision: Add a dedicated paginated viewer endpoint `GET /api/v1/viewer/sessions` supporting `scope=suspended` (with optional `workspace_id`, `q`, `limit`, `offset`) and `scope=children` (with `parent_id`, optional `child_kind`, `limit`, `offset`) returning wire `SessionRow` entries plus `interned`, `total`, `has_more`, and `next_offset`.
  Rationale: Existing `/api/v1/sessions` and `/api/v1/sessions/{id}/subagents` return public `ApiSession` shapes, omit reviewers, and lack pagination. Returning standard wire `SessionRow` + `interned` lets both `web/` and `desktop/` reuse `resolveSessionInterned` and all existing row rendering with zero schema duplication.
  Date/Author: 2026-12-10 / Parent orchestrator

- Decision: Store on-demand fetched stopped rows in a separate bounded `onDemandSessionsById` map in `useSessionStore` (accessed via `selectSessionRow(state, id)`), never inserting stopped rows into the live `sessionsById` map.
  Rationale: Keeps `sessionsById` strictly equal to the server's live feed (avoiding contamination of live counts, dashboard filters, and SSE snapshot replacement), supports direct URL navigation to stopped sessions, and allows smooth live-to-stopped transitions for an already-open conversation without showing an infinite loading spinner.
  Date/Author: 2026-12-10 / Parent orchestrator

- Decision: Decouple prompt history persistence from prompt delivery via a non-blocking, writer-owned in-memory backlog (`store.EnqueueUserPrompt`) drained by the database writer goroutine and flushed on `CloseDatabaseWriter`, while updating `recordUserPromptWithConn` to reuse the writer's persistent `*Connection`.
  Rationale: Unlike bounded channel sends (`DatabaseWriterEnqueue`), a mutex-guarded slice + wake signal owned by the writer never blocks callers even when SQLite is busy for seconds, preserves shutdown durability and command-ID deduplication, eliminates two unnecessary SQLite connection opens per prompt, and keeps `server_api_turns.go`'s held-prompt interrupt contract intact.
  Date/Author: 2026-12-10 / Parent orchestrator

- Decision: Implement incremental streaming Markdown by splitting completed top-level Markdown blocks at blank-line boundaries outside open code fences (` ``` ` / `~~~`), rendering completed blocks in memoized subcomponents and re-parsing only the trailing open block, while falling back cleanly to single-pass rendering when reference-link definitions (`[label]: ...`) are present.
  Rationale: Eliminates the $O(L^2)$ streaming bottleneck without adding third-party dependencies or risking broken GFM fences/tables/reference links, and keeps the finalized non-streaming render path completely identical to today.
  Date/Author: 2026-12-10 / Parent orchestrator

- Decision: Replace numeric `offset`/`next_offset` pagination on `GET /api/v1/viewer/sessions` with opaque base64url JSON keyset `cursor`/`next_cursor` pagination using the exact same comparators as sorting.
  Rationale: Prevents skipped or duplicated rows when suspended sessions are resumed/destroyed or children change attention rank between page requests.
  Date/Author: 2026-12-10 / Parent orchestrator (Round 2 review)

- Decision: Unify all paginated `getViewerSessions` callers (`SuspendedSessions`, `SubagentsSheet`, `DashboardView`, and desktop `Sidebar`/`SidePanel`) onto a single shared `web/src/features/useViewerSessionsPage.ts` hook (removing `desktop/src/app/useViewerPages.ts`), and replace the custom regex `streamingMarkdown.ts` block splitter with length-adaptive throttling (`streamingMarkdownIntervalMs` in `TranscriptRow.tsx`, 100 ms up to 2 KB scaling linearly to 1,000 ms at 20 KB+).
  Rationale: Selected by the user on the Round-3 review check-in (`dec_a6e09db691a82dfd65f86bb63c29e819`). Eliminates divergent refresh/abort/cleanup bugs across the four paginated views by construction (automatic `sessionRemovalEpoch` refresh in one place) and removes all custom CommonMark nesting edge cases while capping streaming re-parse CPU even on single long code fences.
  Date/Author: 2026-12-10 / User decision + Parent orchestrator (Round 3 check-in)

- Decision: Add scoped catalog invalidation hints (`suspended_sessions_changed` and sorted `children_changed_parents`) to `viewerFrameDelta`, subscribe `useViewerSessionsPage` only to its own scope epoch plus reconnect `catalogResetEpoch` while atomically replaying already-loaded pages, track `CachedTranscript.historyLoaded` explicitly in `useTranscriptStore` so live-to-history transitions and explicit refreshes replace live entries with complete stored history, drain `promptHistoryQueue` before synchronous prompt-history writes in `database_writer.go`, and pass the paginated row as immediate menu fallback in `desktop/src/app/SessionMenu.tsx` (clearing to error/retry UI if revalidation fails).
  Rationale: Closes all five Round-4 review findings structurally: excluded-session mutations from other clients invalidate open pages immediately without unrelated subagent churn wiping or aborting multi-page pagination; live-to-stopped transcript transitions never stick on stale live cache; queued vs synchronous prompt history preserves exact FIFO order and draft deduplication; desktop menus on suspended sidebar rows open on the first click while still surfacing fetch errors.
  Date/Author: 2026-12-10 / Parent orchestrator (Round 4 review)

- Decision: Share `viewerSuspendedRow` between `viewerSessions` and `viewerFeed.delta` so root sessions entering/leaving the suspended catalog while staying in the live feed still emit `suspended_sessions_changed`; emit changed/removed excluded session IDs in `detail_changed` (no stopped row payload) and mark only locally cached/in-flight on-demand rows stale in `useSessionStore` so open conversations, Move, Resume, desktop splits, and desktop menus refresh automatically; extend server-side `scope=suspended` search (`viewerSuspendedMatchesSearch`) to cover message-snippet and location fields; and sync desktop split transcripts in `useSplitConversation` on `historyOnly`/`readable` transitions.
  Rationale: Closes all four Round-5 review findings without leaking stopped snapshots into browser state or bloating `detailEpochs` for untracked sessions.
  Date/Author: 2026-12-10 / Parent orchestrator (Round 5 review)

- Decision: Make the server the sole search filter owner for `suspended.rows` in `desktop/src/app/Sidebar.tsx` (passing `serverMatched` IDs into `buildGroups` for both display and `visibleSessionIds`, with synchronous query-key gating in `useViewerSessionsPage.ts`), and add `CachedTranscript.historyEpoch` in `web/src/stores/useTranscriptStore.ts` incremented on every live↔history mode switch so in-flight `loadEarlierHistory` responses/errors from before a mode change are discarded.
  Rationale: Selected by the user on the Round-6 review check-in (`dec_cdbe6e72cb0f1458e2bc93439397ac98`). Eliminates dual-predicate search filtering in desktop sidebar and mode-switch pagination cursor corruption in `useTranscriptStore`.
  Date/Author: 2026-12-10 / User decision + Parent orchestrator (Round 6 check-in)

- Decision: Pin mounted open sessions against 64-entry on-demand LRU eviction via ref-counted `retainSessionDetail(id)` in `useSessionStore.ts` (called across `useConversationRoute`, `desktop/Conversation`, `MoveView`, `SuspendedSessions`, `DashboardView`, and `desktop/SessionMenuHost`); render only loaded children before `Load more` in `SubagentsSheet.tsx` (and place `Load more` below loaded reviewers in `desktop/SidePanel.tsx`); and omit `q` in `desktop/Sidebar.tsx` when the filter matches a substring of localized `t('Suspended')` so translated status searches work in every locale.
  Rationale: Closes all three Round-7 P2 findings structurally without adding extra refetch loops or leaking untranslated status assumptions to the server.
  Date/Author: 2026-12-10 / Parent orchestrator (Round 7 review)

- Decision: Make `GET /api/v1/viewer/sessions?scope=suspended&q=...` the sole search matcher for desktop suspended rows (`desktop/Sidebar.tsx` always sends `q` and trusts `serverMatched`, while `server_handlers.go` matches localized suspended status labels in `viewerSuspendedMatchesSearch`), and track `historyStale` + `historyOrdinal` in `useTranscriptStore.ts` (shared via `isHistoryStale` with desktop `useSplitConversation`) so cached stored history refreshes when an inactive parked child runs again or advances its event ordinal.
  Rationale: Closes all three Round-8 P2 findings cleanly under single-owner predicates.
  Date/Author: 2026-12-10 / Parent orchestrator (Round 8 review)

- Decision: Extract one shared `useRetainedSessionDetail(id)` hook in `web/src/stores/useSessionStore.ts` for all 7 web + desktop open-session surfaces (`useConversationRoute`, `MoveView`, `SuspendedSessions`, `DashboardView`, `SessionActionModal`, desktop `Conversation`, desktop `SessionMenuHost`), extend `useTranscriptStore` with `watchConversation`/`unwatchConversation` so `startTranscriptSync` owns both primary and desktop split panes (deleting duplicate sync logic in `useSplitConversation`), remove cross-locale `localizedSuspendedLabels` from `server_handlers.go` (searching session data and canonical English lifecycle only), and base desktop `Sidebar` empty/no-match feedback on actual matched rows and loading state.
  Rationale: Selected by the user on the Round-9 design check-in (`dec_4fbb82b575d4b4143f7b4e64ad511b4e`). Net code reduction across 9 files eliminating all three recurring defect families structurally.
  Date/Author: 2026-12-10 / User decision + Parent orchestrator (Round 9 check-in)

- Decision: Apply server-owned suspended search consistently to live-retained suspended rows in `desktop/Sidebar.tsx`, queue an immediate replacement read in `loadStoredHistory` when an open session changes during its initial history fetch, scope `useRetainedSessionDetail` error callbacks with effect cancellation so route switches never leak an earlier session's error, and narrow `desktop/TerminalDrawer.tsx` subscriptions to only its focused session and mounted terminal IDs.
  Rationale: Closes all four Round-10 P2 findings from Reviewer 1 (Reviewer 2 was already clean).
  Date/Author: 2026-12-10 / Parent orchestrator (Round 10 review)

- Decision: Guard in-flight `loadStoredHistory` and live `getConversation` responses/errors in `useTranscriptStore.ts` against session mode flips so a stale response never overwrites the new mode; avoid advancing `suspendedCatalogEpoch` when an unrelated live top-level session is created in `useSessionStore.ts`; and decouple background `scopeEpoch` invalidations in `useViewerSessionsPage.ts` from the active request controller so an in-flight `loadMore` or multi-page replay finishes before one coalesced follow-up refresh runs.
  Rationale: Closes both Round-11 P2 findings from Reviewer 1 (Reviewer 2 remained clean).
  Date/Author: 2026-12-10 / Parent orchestrator (Round 11 review)

- Decision: Add `scope=stopped` to `GET /api/v1/viewer/sessions` (backed by shared `viewerStoppedRoot` and `isBrowserFeedStopped` in `server_viewer_wire.go`) for the desktop sidebar so dismissed non-resumable `lost` and `destroyed-with-data-loss` roots remain discoverable and actionable without polluting `ResumeView`'s resumable-only `scope=suspended` totals; merge contiguous same-mode history refreshes in `useTranscriptStore.ts` (`mergeRefreshedHistory`) so reconnects preserve loaded older pages and deepest cursor without risking gaps on disjoint refreshes; commit desktop sidebar stopped rows in a `useEffect` with unmount cleanup so hidden-sidebar shortcuts never target stale destroyed sessions; and namespace dynamic `project:`/`target:` group keys in `desktop/src/app/Sidebar.tsx` away from `'suspended'`.
  Rationale: Selected by the user on the Round-12 review check-in (`dec_504b409aaab4a7fff097e4a3049f2df7`, after Oracle flip confirmed the discoverability and reconnect-history regressions). Closes all four Round-12 P2 findings from Reviewer 1 (Reviewer 2 remained clean for a third consecutive round).
  Date/Author: 2026-12-10 / User decision + Parent orchestrator (Round 12 check-in)

- Decision: Close all four remaining "all-sessions" consumers across web and desktop without reintroducing stopped rows into live browser state: (1) expose O(1) `total_sessions` in `wireMetadata` and `metadataFields` for desktop `StatusBar` and `Welcome`; (2) add `scope=search` on `GET /api/v1/viewer/sessions` (matching stopped roots and parked children via `viewerSuspendedMatchesSearch` + `SubagentTaskName` with keyset pagination) consumed via `useViewerSessionsPage` in desktop `CommandPalette` when the query is non-empty, tracking selection by command ID; (3) return `recent_bundle_ids` ordered by activity across all sessions from `GET /api/v1/options` (`launchOptions`) for `NewSessionView` on web and desktop; and (4) retain sessions referenced by `snapshot.LaunchFailures` in `browserFeedScope` so `DashboardView` keeps the Open button for surviving quiet stopped sessions while hiding it for rolled-back/deleted ones.
  Rationale: Selected by the user on the Round-15 review check-in (`dec_0d286b9ba4de8e898f3c430373cfa93a`, after Oracle audit identified the New Session bundle picker and LaunchFailures Open link alongside Reviewer 1's two desktop `Chrome.tsx` P2s).
  Date/Author: 2026-12-10 / User decision + Parent orchestrator (Round 15 check-in)

- Decision: In filtered `GET /api/v1/viewer/sessions?scope=stopped&q=...`, collect, sort, count (`total`), slice (`page`), and cursor (`next_cursor`) direct matches only, then append each selected page hit's connected excluded ancestor chain (walking through live intermediates, cycle-guarded, stopping on missing or out-of-workspace parents) as context on the same page.
  Rationale: Selected by the user on the Round-18 review check-in (`dec_1939eb2896e5de27f315393f7a5fb8e1`, incorporating Oracle's fan-out warning). Keeps matching parked children attached to their ancestors on every page without splitting across pages or fanning out thousands of matching siblings under one root.
  Date/Author: 2026-12-10 / User decision + Parent orchestrator (Round 18 check-in)

- Decision: Fix all five Round-21 UI precision findings directly without changing Go or adding new mechanisms: scope `desktop/SidePanel.tsx` `Review` to `session.id` / `session.reviewer_session_ids`; pin the active command ID via `useLayoutEffect` in `desktop/Chrome.tsx` `CommandPalette` on initial match and disappear-fallback; pass `parentRow` down recursive `desktop/Sidebar.tsx` rows for reviewer badge detection; initialize `useViewerSessionsPage.ts` `loading` from `enabled` (both initial state and query-key reset) and gate loading/error/empty/count copy in `DashboardView.tsx` and `SuspendedSessions.tsx`.
  Rationale: Selected by the user on the Round-21 review check-in (`dec_17b07962945c5e42df2bbdb38bc96f71`, after Oracle verified all five findings).
  Date/Author: 2026-12-10 / User decision + Parent orchestrator (Round 21 check-in)

## Outcomes & Retrospective

All implementation milestones and Round 1–4 review refinements are complete and validated against Go tests (`store`, `server`, `daemon`), full web checks (`l10n`, `typecheck`, 34 Vitest files / 358 tests, production Vite bundle rebuild into `go/internal/server/data/web/dist`), and desktop `node:test` suites (10/10 passing; note `desktop/node_modules` could not install offline due to uncached `webcrypto-core-1.9.2`).

Before/after benchmark comparison on the same host (Threadripper PRO 9985WX, Linux amd64; 16,000 total sessions = 100 live + 15,900 stopped/parked, 200 active conversations, 20 KB streaming Markdown over 100 ticks):

    Go server (16,000 stored sessions):
      wireSnapshot + jsonvalue.Marshal:  1,757 ms -> 17.4 ms (101x) | 530 MB -> 3.7 MB | 19.1 MB -> 158 KB raw JSON
      SSE connect interned keys:         1,622 ms ->  8.2 ms (197x) | 425 MB -> 1.3 MB
      viewerFeed.write (1 live row):      0.47 ms -> 0.27 ms (1.8x) | 109 KB ->  36 KB
      viewerFeed.write (transcript tick): 0.13 ms -> 0.0095 ms (14x)| 575 KB -> 240 B / 5 allocs
      GET /api/v1/viewer/sessions (p=50):  n/a    ->  7.3 ms        |  2.0 MB | 59 KB raw JSON

    Web frontend (16,000 stored -> 100 live in browser state, Vitest on Node v24.15.0):
      JSON.parse + applySnapshot:         50.6 ms -> 0.58 ms (87x)  | 12.5 MB -> 134 KB JSON
      applyFrame (1 row + 200 versions):  7.31 ms -> 0.060 ms (122x)
      applyFrame (0 rows, metadata only): 6.95 ms -> 0.0094 ms (739x; 0.0084 ms even at 16k live rows, ref preserved)
      useAttentionCount x 4 shell mounts: 9.70 ms -> 0.0002 ms (O(1) scalar; 0.0001 ms even at 16k live rows)
      DashboardView filter + sort:       10.60 ms -> 0.015 ms (711x)
      NotificationsView derived scans:    7.06 ms -> 0.013 ms (543x)
      pruneElicitationSubmissions:        3.39 ms -> 0.0028 ms (1210x; 0.0022 ms even at 16k live rows)
      Streaming Markdown (0->20KB, 100t): 1,911 ms -> 187 ms (10.2x) | 20KB tick: 36.8 ms -> 1.49 ms (25x)

Key lessons caught during parent review before code review:
- Initial `server_viewer_feed.go` called `browserFeedScopeOf` on every SSE wake/delta (scanning 16k sessions 3x per delta); refactoring `viewerFeed.scope` to maintain `openDecisionCounts`, `directHolders`, and `holderCounts` incrementally kept steady-state server deltas at 0.27 ms and transcript-only ticks at 9.5 microseconds.
- Initial `database_writer.go` set `promptHistoryClosed` outside `drainPrompts`, leaving a narrow shutdown window where an accepted prompt could be dropped; moving `promptHistoryClosed = true` atomically into the closing empty-queue check closed the race structurally.
- Pre-existing unrelated test note: `TestSettingsRoutesHideLiteralSecretsAndSaveThroughTheSharedModel` in `go/internal/server` currently fails on `master` due to a French settings translation golden mismatch unrelated to this change.

## Context and Orientation

Mjolnir's web viewer is a React 19 + TypeScript + Zustand 5 + Vite 6 single-page application in `web/src/` that builds into `go/internal/server/data/web/dist` (embedded into the Go binary). The Electron/desktop frontend in `desktop/src/app/` directly imports `web/src/stores/useSessionStore.ts`, `web/src/api/client.ts`, `web/src/api/types.ts`, and `web/src/features/resume/ResumeView.tsx`. Both frontends localize all user-facing strings through `web/src/l10n/` (`t`, `tf`, `tn`, `tc`) checked by `web/scripts/l10ncheck.mjs`.

On the Go backend, the daemon maintains the full session state in `go/internal/daemon/` and publishes in-process `ViewerSnapshot` values to `go/internal/server/` via `BrowserSource` (`state.browser.Views`) and `state.snapshotRx`. The HTTP server exposes:
- `GET /api/v1/snapshot` (`go/internal/server/server_handlers.go:snapshot`, projecting via `wireSnapshot` in `go/internal/server/server_viewer_wire.go`).
- `GET /api/v1/viewer/events?format=changes` (`go/internal/server/server_handlers.go:publishBrowserChanges`, encoding frames via `viewerFeed` in `go/internal/server/server_viewer_feed.go`).
- `GET /api/v1/sessions/{session_id}/row` (`go/internal/server/server_handlers.go:sessionRow`, returning one full detail row via `wireDetailRow` for any session in the full in-process snapshot).
- `POST /api/v1/actions` (`go/internal/server/server_handlers.go`) and `POST /api/v1/sessions/{session_id}/prompt` (`go/internal/server/server_api_turns.go`), which deliver human prompts through `go/internal/daemon/daemon_state.go:submitHumanPrompt` and `go/internal/daemon/server_runtime_actions.go:recordUserPrompt` into `go/internal/store/database_prompts.go` and the single-threaded database writer in `go/internal/store/database_writer.go`.

A "stopped session" in Mjolnir is a session whose durable `core.SessionState` is `SessionStateStopped` (wire `State: "suspended"`), `SessionStateLost` (`"lost"`), or `SessionStateDestroyedWithDataLoss` (`"destroyed_with_data_loss"`), as well as a subagent/reviewer session (`SubagentParentID != nil`) whose state is `SessionStateParked` (`"parked"`, meaning its worker process was stopped and it can be resumed on demand).

## Plan of Work

### Milestone 1: Go Server Browser Feed Scoping, Wire Fast Paths, and On-Demand Viewer Endpoint

Goal: Keep stopped sessions and parked subagents out of `/api/v1/snapshot` and `/api/v1/viewer/events?format=changes`, eliminate the duplicate full-session `WireRowOf` pass on SSE reconnect, and serve suspended sessions and parent child lists on demand via `GET /api/v1/viewer/sessions`.

In `go/internal/server/server_viewer_wire.go`:
1. Add a package-level map `summaryFieldSet` built once from `summaryFields` so `projectRow` filters fields in $O(1)$ per field instead of linear `slices.Contains`.
2. Add `browserFeedIncluded(snapshot *ViewerSnapshot) map[string]struct{}` (or a small helper `browserFeedScope` with `includes(session *ViewerSession) bool`) implementing the exact live + exceptional predicate:
   - Collect `openDecisionSessions`: every `card.SessionID` in `snapshot.DecisionCards` where `card.Status == core.DecisionCardStatusOpen`.
   - Define `isDirectlyIncluded(session *ViewerSession) bool`:
     - Exceptional override (always included): `session.Operation != nil || session.Transitioning || session.MoveRecovery != nil || len(session.PendingElicitations) > 0 || session.NotificationCard != nil || hasOpenDecision(session.ID)` or `(!session.NotificationsIgnored && session.Verdict.NeedsPerson && (session.Attention == core.SessionAttentionNeedsInput || session.Attention == core.SessionAttentionImportant || session.Attention == core.SessionAttentionFailed || session.Attention == core.SessionAttentionUnreachable))`.
     - Live state: `session.Capabilities.Open || session.Verdict.LiveDashboard || !isStoppedOrParkedSubagent(session)`, where `isStoppedOrParkedSubagent(session)` is true when `session.State == "suspended" || session.State == "lost" || session.State == "destroyed_with_data_loss" || (session.SubagentParentID != nil && session.State == "parked")`.
   - Holder closure: for any directly included session with `session.FormHolder != nil`, also include `*session.FormHolder`; if a directly included subagent has `len(session.PendingElicitations) > 0 && session.SubagentParentID != nil`, also include `*session.SubagentParentID`.
   - Add a fast per-row check `sessionDirectlyIncluded(session, openDecisionSessions)` plus holder-closure lookup so `wireSnapshot`, `internedKeysFromSessions`, and `viewerFeed.delta` all share the exact same single owner of membership!
3. Update `wireSnapshot` to iterate `snapshot.Sessions.Iter()` and serialize only rows included by the browser feed scope.
4. Update `internedKeysFromSessions` (renamed/parameterized to accept the snapshot or included set) to compute interned keys directly from the included sessions' five interned fields (`AvailableCommands`, `Capabilities`, `ConfigOptions`, `CompatibleResumeTargets`, `IncompatibleResumeTargets`, skipping fields omitted when `isSummary(session)` is true — for summary rows, only `Capabilities` is present!) without calling `WireRowOf` or marshaling/parsing full session JSON. Deduplicate repeated field pointers/values with a local cache if straightforward, preserving exact SHA-256 key parity with `internKey`.

In `go/internal/server/server_viewer_feed.go`:
1. Add `previousMetadata jsonvalue.Object` and `previousIncluded map[string]struct{}` (or compute previous/current scope transitions cleanly) on `viewerFeed`.
2. In `viewerFeed.write`:
   - When `len(f.knownInterned) == 0`, populate `f.knownInterned` via the fast scoped `internedKeysFromSnapshot(base)`.
   - Filter `conversationVersions` to only session IDs included in `current` so excluded stopped sessions never emit transcript-version SSE frames.
   - Maintain `f.previousMetadata` so `changedMetadata` reuses the previously encoded metadata object when available instead of serializing and parsing `previous` again on every delta.
3. In `viewerFeed.delta`:
   - Compute `prevOpenDecisions` / `currOpenDecisions` (and holder sets for included rows — small sets, typically 0–20 entries!).
   - Gather candidate IDs whose wire representation or membership could have changed:
     (a) every `id` yielded by `previous.Sessions.Rows.Changes(current.Sessions.Rows, (*ViewerSession).Equal)`, plus
     (b) every `card.SessionID` whose open-decision-card membership changed between `previous.DecisionCards` and `current.DecisionCards` (iterating `previous.DecisionCards.Changes(current.DecisionCards, DecisionCardWireEqual)`), plus
     (c) any `FormHolder` or reviewed-parent ID whose holder closure flipped.
   - For each candidate `id`:
     - Let `wasIn = prevScope.contains(id)` and `nowIn = currScope.contains(id)`.
     - If `!wasIn && !nowIn`: skip completely (zero JSON work!).
     - If `wasIn && !nowIn`: append `viewerDeltaSession{ID: id}` (removal `[id, null]`).
     - If `!wasIn && nowIn`: project `nextRow` via `WireRowOf`, record any new interned keys, and append `viewerDeltaSession{ID: id, Row: projected.Row}` (insertion).
     - If `wasIn && nowIn`: run the existing `WireRowOf` diff (`unchanged` -> `detailChanged` if summary, else emit changed row + new interned keys).
   - Ensure `sessions` delta entries remain deterministic (sorted by ID if candidates came from multiple sources, deduplicated).

In `go/internal/server/server_handlers.go` and `go/internal/server/server_routes.go`:
1. Register viewer-authenticated route `GET /api/v1/viewer/sessions` (handled by `viewerSessions` in `server_handlers.go`).
2. Implement `viewerSessions`:
   - Query params (`viewerSessionsQuery`): `scope` (`"suspended"` or `"children"`), `workspace_id` (optional), `parent_id` (required when `scope == "children"`), `child_kind` (optional `"subagent"` or `"reviewer"`), `q` (optional search substring), `limit` (default 50, clamped 1..200), `offset` (default 0, >=0). Reject unknown/invalid scopes with 400.
   - Read `views, err := state.browser.Views(nil)`.
   - For `scope == "suspended"`: collect non-subagent rows where `row.Lifecycle == sessionruntime.ViewerLifecycleCategorySuspended || row.Capabilities.Resume` (matching `SuspendedSessions.tsx:145-146`), filtered by `workspace_id` if provided and case-insensitive substring `q` matching `Title`, `ID`, `ProjectLabel`, or `TargetID` if provided. Sort by `UpdatedAt` descending, then `ID` ascending.
   - For `scope == "children"`: look up `parent, ok := snapshot.Sessions.Get(parentID)`; if missing return 404. Collect all child rows referenced by `parent.SubagentSessionIDs` (filtering by `reviewer` vs `subagent` using `parent.ReviewerSessionIDs` when `child_kind` is set; including both live and stopped/parked children). Sort by attention rank then recency (`LastMessageAtMs` / `LastActivityAtMs` / `UpdatedAt`) then title/ID (matching `DashboardView.tsx` / `SubagentsSheet.tsx`).
   - Slice `[offset : min(offset+limit, total)]`, project ONLY the sliced rows through `WireRowOf`, merge their `Interned` maps, and return `200 OK` JSON `{ "sessions": [...], "interned": {...}, "total": N, "has_more": bool, "next_offset": M }` with `Cache-Control: no-store`.

Update existing Go viewer tests in `go/internal/server/server_viewer_*_test.go` where fixtures assumed stopped rows stayed in `/api/v1/snapshot`, and add dedicated tests covering:
- Stopped top-level sessions and stopped/parked subagents are excluded from `/api/v1/snapshot` and `/api/v1/viewer/events?format=changes`.
- Stopped sessions with an active operation, pending elicitation, unsettled notification, or open decision card ARE included, and emit `[id, null]` as soon as the condition clears (including when only a decision card closes without the session row changing).
- Live-to-stopped transition emits `[id, null]`; stopped-to-live (resume) emits `[id, row]`.
- `GET /api/v1/sessions/{id}/row` still returns full detail for stopped sessions.
- `GET /api/v1/viewer/sessions` pagination, workspace filtering, search `q`, `scope=children` (all / subagents / reviewers), and 400/404 handling.
- Parity test asserting fast `internedKeysFromSnapshot` produces the exact same key set as projecting every included row with `WireRowOf`.

### Milestone 2: Unblock Prompt Submission from SQLite Writer Latency

Goal: Make prompt submission return immediately from prompt-history recording without waiting on the single-threaded SQLite writer, while eliminating two redundant SQLite connection opens per prompt and preserving graceful shutdown draining and held-prompt interrupt tests.

In `go/internal/store/database_prompts.go`:
1. Refactor `recordUserPromptTo` and `recordPromptTextTo` into `recordUserPromptWithConn(conn *Connection, sessionID, commandID, text string) error` and `recordPromptTextWithConn(conn *Connection, sessionID, bundleID string, commandID *string, text string) error` that reuse the supplied persistent writer `*Connection` directly inside a single `BEGIN IMMEDIATE` transaction (querying `session_contexts` on the same transaction instead of opening a separate reader and a separate writer connection). Keep `recordUserPromptTo(path, ...)` / `recordPromptTextTo(path, ...)` as thin wrappers opening a connection only for direct-path/test helpers when no writer connection is supplied.
2. Update `RecordUserPrompt` and `RecordAbandonedPrompt` to pass the writer callback's `conn *Connection` directly into `recordUserPromptWithConn` / `recordPromptTextWithConn`.
3. Add `EnqueueUserPrompt(sessionID, commandID, text string)` that submits a non-blocking prompt-history item to the database writer's async prompt backlog (falling back to synchronous `RecordUserPrompt` only if no database writer is active, e.g. isolated unit tests without a started writer, or executing via an async helper with `slog.Warn` on error).

In `go/internal/store/database_writer.go`:
1. Add a mutex-protected unbounded FIFO backlog (`promptHistoryMu sync.Mutex`, `promptHistoryQueue []queuedUserPrompt`, `promptHistoryClosing bool`, `promptHistoryNotify chan struct{}` buffered size 1, and a wait condition/channel for draining) owned by `DatabaseWriter`.
2. Add `EnqueueUserPrompt(sessionID, commandID, text string)` on `DatabaseWriter`: acquires `promptHistoryMu`, if closing returns immediately (or logs), appends to `promptHistoryQueue`, performs non-blocking send to `promptHistoryNotify`, releases mutex — guaranteed $O(1)$ and non-blocking even when SQLite is busy for seconds.
3. Update the writer event loop (`run()`) to also select on `promptHistoryNotify` and drain queued user prompts on its persistent `*Connection` via `recordUserPromptWithConn`, logging any error at `slog.Warn` (never failing the writer loop). When draining/shutting down (`Close`), set `promptHistoryClosing = true` after accepting the shutdown barrier, drain all remaining `promptHistoryQueue` entries before closing the SQLite connection.
4. Add `FlushUserPrompts(ctx context.Context) error` (exported in `store` for tests) that waits until all already-enqueued prompt-history items have been processed by the writer.

In `go/internal/daemon/daemon_state.go` and `go/internal/daemon/server_runtime_actions.go`:
1. In `daemon_state.go`: update `submitHumanPrompt` (`:1597-1605`) and `submitStartupPrompt` (`:1622-1629`) to call `store.EnqueueUserPrompt(sessionID, commandID, text)` instead of blocking on `store.RecordUserPrompt`.
2. In `server_runtime_actions.go`: update `recordUserPrompt` (`:81-95`) to call `store.EnqueueUserPrompt(sessionID, commandID, text)` directly (returning immediately without blocking on SQLite). Leave `server_api_turns.go:412-424`'s held-prompt interrupt guard and `FakeBackend` interface completely intact so `TestAnInterruptDuringTheHistoryWriteWithdrawsAReadySessionsPrompt` continues to verify withdrawal semantics.

Add unit tests in `go/internal/store/database_prompts_test.go` (or a new test in `go/internal/store/`) proving:
- `EnqueueUserPrompt` returns immediately (<10 ms) even while the database writer is blocked inside a slow write job.
- Once the slow job finishes, the enqueued prompt is persisted and deduplicated by `command_id`, and `CloseDatabaseWriter` drains queued prompts before closing.

### Milestone 3: Frontend (`web/` and `desktop/`) On-Demand Loading, Incremental Store/Selectors, and $O(L)$ Streaming Markdown

Goal: Make both the web viewer and desktop app consume the scoped live feed cleanly, load stopped/suspended/child sessions on demand, eliminate per-delta full-map cloning and 4× attention scans, and replace $O(L^2)$ streaming Markdown with incremental block-split rendering.

1. **API Client & Types (`web/src/api/types.ts`, `web/src/api/client.ts`)**:
   - Add `ViewerSessionsQuery` and `ViewerSessionsResponse` types (`sessions: WireSessionRow[]`, `interned?: InternedTable`, `total: number`, `has_more: boolean`, `next_offset: number`).
   - Add `getViewerSessions(params: ViewerSessionsQuery, signal?: AbortSignal): Promise<ViewerSessionsResponse>` calling `GET /api/v1/viewer/sessions?...` and resolving `interned` entries into `SessionRow[]` (or returning `{ rows: SessionRow[], total, has_more, next_offset }`).

2. **Incremental `useSessionStore` & Bounded On-Demand Cache (`web/src/stores/useSessionStore.ts`, `web/src/stores/selectors.ts`, `web/src/components/shell/useSessionSelectors.ts`)**:
   - Add `onDemandSessionsById: Record<string, ViewerSession>` and `onDemandOrder: string[]` (bounded LRU of 64 entries, cleared on sign-out) plus helper `selectSessionRow(state, id): SessionRow | undefined` returning `state.sessionsById[id] ?? state.onDemandSessionsById[id]`.
   - Update `ensureSessionDetail(id)`:
     - If `id` is in `sessionsById` and already fresh detail (`detail !== false && !staleDetailIds[id]`), return it.
     - If `id` is NOT in `sessionsById` and already present in `onDemandSessionsById` (unless `force` is requested), return it; otherwise fetch `GET /api/v1/sessions/{id}/row` and store the returned `ViewerSession` in `onDemandSessionsById` (or into `sessionsById` if the session entered live state while the fetch was in flight, guarded by `detailEpochs`).
     - Add `refreshSessionRow(id)` (or `ensureSessionDetail(id, { force: true })`) for refreshing an already-cached on-demand stopped row (for example after Rename/Suspend/Resume/elicitation changes or when a live session transitions to stopped while open!).
   - In `applyFrame`:
     - Only allocate a new `interned` object if `frame.interned` is non-empty.
     - Only allocate new `sessionsById`, `staleDetailIds`, `detailEpochs` when `changes.length > 0 || (frame.detail_changed?.length ?? 0) > 0`. When a frame has 0 session changes (metadata-only tick), preserve `current.sessionsById`, `current.staleDetailIds`, and `current.detailEpochs` by exact reference!
     - Only allocate new `conversationVersions` when at least one entry is added, updated, or deleted.
     - When a row enters `sessionsById`, delete its ID from `onDemandSessionsById` (live feed is sole owner).
     - Track `removedSessionIds` on a removal delta (`[id, null]`): if a live row was removed AND it was already open or held (or let `useConversationRoute` / `MoveView` / `desktop/Conversation` detect removal via `useEffect` and call `ensureSessionDetail(id, { force: true })` while keeping the last known row briefly or immediately hydrating it into `onDemandSessionsById` — even cleaner: when `[id, null]` removes a row that is currently the active route's `sessionId` or `desktop`'s open session, `ensureSessionDetail(id, { force: true })` fetches its updated stopped row from `/row` into `onDemandSessionsById` so it transitions seamlessly from live to stopped without spinning forever! And if `/row` returns 404 because the session was destroyed, store `detailErrors[id]` so the UI shows a clear "Session not found" error instead of an infinite spinner!).
   - Incremental derived state inside `useSessionStore`:
     - Maintain `attentionRowIds: ReadonlySet<string>` (rows matching `rowNeedsAttention(row)`), `elicitationRowIds: ReadonlySet<string>` (rows carrying `pending_elicitations`, `pending_elicitation_ids`, `pending_elicitation_count > 0`, or elicitation `notification_card`), and scalar `attentionCount: number` (computed from `attentionRowIds`, `decisionCards`, `sessionsById`, and `meta?.launch_failures`).
     - Update `attentionRowIds` and `elicitationRowIds` incrementally in $O(\Delta)$ on every `applyFrame` and `ensureSessionDetail` (and once in $O(S_{\text{live}})$ on `applySnapshot`), recomputing `attentionCount` in $O(|\text{attentionRowIds}| + |\text{decisionCards}|)$ (typically <20 items, <0.01 ms!).
     - Simplify `useAttentionCount()` (`web/src/components/shell/useSessionSelectors.ts`) to `return useSessionStore(state => state.attentionCount);` — strictly $O(1)$, zero allocations, zero re-renders unless the count integer changes!
     - Update `pruneElicitationSubmissionsForSessions` to inspect only `elicitationRowIds` (plus `extraSession` if given), turning an $O(S)$ scan per delta into $O(\text{live elicitations})$ (typically 0–2 rows!).

3. **On-Demand Views in `web/src/` and `desktop/src/app/`**:
   - `web/src/features/resume/SuspendedSessions.tsx` (also used by `desktop/src/app/Pages.tsx`):
     - Replace `Object.values(sessionsById).filter(...)` with on-demand `getViewerSessions({ scope: 'suspended', workspace_id: allWorkspaces ? undefined : workspaceId, limit: 50, offset })`, appending pages on a "Load more" button and showing total count.
     - Refresh the list when `allWorkspaces`/`workspaceId` changes, after a successful resume/destroy action, or when `liveSessionCount` / session removals occur while mounted.
     - Look up `selected` via `selectSessionRow(state, selectedId) ?? fetchedById[selectedId]` and call `ensureSessionDetail(selectedId)` on selection so resume preflight works identically.
   - `web/src/features/conversation/SubagentsSheet.tsx` & `web/src/features/dashboard/DashboardView.tsx`:
     - When viewing a parent's subagents/reviewers (`SubagentsSheet` or `DashboardView` with `subagentParentId`), fetch `getViewerSessions({ scope: 'children', parent_id, child_kind })` on demand and overlay any live rows from `sessionsById` on top (so live children stay real-time while stopped/parked children appear immediately!).
     - Resolve `parent` and breadcrumb ancestors via `selectSessionRow` + `ensureSessionDetail` for any absent ancestor.
     - Wrap `SessionCard` in `React.memo` and replace `const meta = useSessionStore(state => state.meta)` in `DashboardView` with narrow selectors (`workspaces`, `notices`, `launch_failures`) so `server_time_ms` ticks don't re-render the dashboard on every delta.
   - `web/src/features/conversation/ConversationView.tsx`, `ConversationHeader.tsx`, `web/src/components/shell/useConversationRoute.ts`, `web/src/features/move/MoveView.tsx`, `web/src/features/lifecycle/SessionActionModal.tsx`, `web/src/components/shell/MobileHeader.tsx`, `web/src/features/notifications/InlineElicitationCard.tsx`, `web/src/stores/useTranscriptStore.ts`:
     - Use `selectSessionRow(state, id)` everywhere a specific session is read by ID.
     - In `useConversationRoute.ts` (and `MoveView.tsx`, `SessionActionModal.tsx`): trigger `ensureSessionDetail(sessionId)` not only when `detail === false || stale`, but also when `!selectSessionRow(state, sessionId)` (absent stopped session!), and show `detailError` cleanly in `ConversationView` if `!session && detailError` (so deleted/404 sessions don't spin forever!).
     - When an open session is removed from live `sessionsById` via a `[id, null]` delta (e.g. user suspended it while viewing it), automatically fetch its updated stopped detail into `onDemandSessionsById` so the conversation stays visible with read-only history and Resume controls.
     - In `MobileHeader.tsx`: subscribe only to the active route's specific session row (`selectSessionRow(state, routeSessionId)`) instead of the entire `sessionsById` map!
   - `web/src/features/notifications/NotificationsView.tsx`:
     - Replace whole-`meta` subscription with narrow selectors (`workspaces`, `server_time_ms` only where needed or memoized without invalidating decision lists).
     - Key the `useLayoutEffect` (`:172-187`) on a primitive `orderedDecisionKey` string instead of the `orderedDecisions` array identity so unrelated deltas never trigger forced synchronous `getBoundingClientRect()` reflows.
   - `desktop/src/app/`:
     - `Sidebar.tsx`: build the live tree from `sessionsById`; load suspended sessions on demand via `getViewerSessions({ scope: 'suspended', q: filter, limit: 50, offset })` only when the `Suspended` group is unfolded or when the search filter `filter` is non-empty, with a "Load more" button when `has_more` is true.
     - `SidePanel.tsx`: fetch `getViewerSessions({ scope: 'children', parent_id: root.id })` on demand for `Review` and `Agents` tabs, overlaid with live `sessionsById`.
     - `Conversation.tsx`, `SessionMenu.tsx`, `Chrome.tsx`, `Pages.tsx`, `App.tsx`, `TerminalDrawer.tsx`: use `selectSessionRow` + on-demand `ensureSessionDetail` so opening or transitioning any stopped session (including split pane and command palette) works cleanly.

4. **$O(L)$ Incremental Streaming Markdown & Transcript Polish (`web/src/features/conversation/streamingMarkdown.ts`, `TranscriptRow.tsx`, `TranscriptFeed.tsx`, `ConversationView.tsx`)**:
   - Create `web/src/features/conversation/streamingMarkdown.ts` exporting `splitStreamingMarkdownBlocks(text: string): { stableBlocks: string[]; tail: string }`:
     - Single-pass $O(L)$ line scanner tracking CommonMark fenced code blocks (3+ backticks or tildes with matching char and closing length >= opening length, up to 3 leading spaces).
     - If any line outside code fences defines a Markdown link reference (`^\s{0,3}\[[^\]]+\]:`), return `{ stableBlocks: [], tail: text }` (safe single-pass fallback so reference links never break).
     - Split into completed blocks at blank lines outside code fences, avoiding splitting inside indented continuation lines or mid-table/mid-list until a blank line terminates the block. Keep everything after the final blank-line boundary in `tail`.
   - Update `StreamingMarkdown` in `web/src/features/conversation/TranscriptRow.tsx` to render `stableBlocks` via memoized `<MemoMarkdownBlock key={i} text={block} />` components and render only `tail` via `<MarkdownContent text={tail} />`.
   - Memoize `visibleOlderItems` and `pendingLocalPrompts` in `ConversationView` / `TranscriptFeed` so they are not recomputed redundantly on every render.
   - Add Vitest unit tests covering `splitStreamingMarkdownBlocks` (normal paragraphs, fenced code blocks with blank lines inside, nested backtick/tilde fences, GFM tables, lists, reference-link fallback), `useSessionStore` incremental `attentionCount` / reference preservation on 0-row deltas / `onDemandSessionsById` live↔stopped transitions, and `SuspendedSessions` / `SubagentsSheet` on-demand loading.
   - Ensure any new UI strings (such as "Load more" or "Show more suspended sessions") use `t()`/`tf()`/`tn()` and update all catalogs (`web/src/l10n/catalogs/{source,es,fr,pt-BR}.json`) so `npm run l10n` passes cleanly.

### Milestone 4: Bundle Rebuild, Benchmarks, Validation, Review, and Push

Goal: Rebuild the embedded web bundle, prove the speedup with before/after benchmarks, run the relevant Go/web/desktop test suites, complete `request_review`, and push to `origin/master`.

## Concrete Steps

All commands run from the repository root `/home/jonathan/Projects/mjolnir/.mj/clones/9085967db549545b492ddfe4a2fe0495` unless noted.

1. Go server and store unit tests (fast dev toolchain):
       go/scripts/go-dev test ./internal/store -run 'TestRecordUserPrompt|TestEnqueueUserPrompt|TestPromptHistory|TestDatabaseWriter'
       go/scripts/go-dev test ./internal/server -run 'TestViewer|TestSnapshot|TestSessionRow|TestAnInterruptDuringTheHistoryWrite'
       go/scripts/go-dev test ./internal/daemon -run 'TestSubmitHumanPrompt|TestStartupPrompt|TestBrowserView|TestRuntimeFeed'

2. Web frontend dependencies (offline from npm cache if `web/node_modules` is absent), typecheck, tests, l10n, and production bundle rebuild:
       cd web && npm ci --offline
       cd web && npm run typecheck
       cd web && npm run test
       cd web && npm run l10n
       cd web && npm run build

3. Desktop typecheck and tests (if `desktop/node_modules` is available offline):
       cd desktop && npm ci --offline && npm run typecheck && npm run test

4. Full package tests after focused tests pass:
       go/scripts/go-dev test ./internal/store ./internal/server ./internal/daemon

5. Before/after 16k-session Go & Vitest benchmarks: run the same synthetic 16,000-session (100 live + 15,900 stopped/suspended) and 20 KB streaming Markdown benchmarks against the finished code and record the results in `Outcomes & Retrospective`.

6. Clean up `web/node_modules` or `desktop/node_modules` only if needed (both are gitignored; verify `git status` shows only intended tracked source + `go/internal/server/data/web/dist` changes).

## Validation and Acceptance

Acceptance is demonstrated by all of the following observable behaviors:

1. **Stopped sessions excluded from live web state**: `GET /api/v1/snapshot` and `GET /api/v1/viewer/events?format=changes` omit suspended top-level sessions and stopped/parked subagents that have no active operation, open decision card, pending elicitation, or unsettled attention. Transitioning a live session to suspended emits a `[id, null]` removal delta; resuming it emits `[id, row]`. Closing the last open decision card on a stopped session emits `[id, null]` even when the session row itself did not change.
2. **On-demand loading works across web and desktop**: `GET /api/v1/viewer/sessions?scope=suspended` returns paginated suspended rows with accurate `total`, `has_more`, `next_offset`, workspace filtering, and substring search `q`; `GET /api/v1/viewer/sessions?scope=children&parent_id=...` returns all subagents and reviewers (live and stopped). `GET /api/v1/sessions/{id}/row` continues to return full detail for stopped sessions. Opening a stopped session directly by URL or transitioning an open conversation from live to stopped loads it into `onDemandSessionsById` without spinning indefinitely or leaking into live `sessionsById`.
3. **Browser main-thread work per SSE delta drops from ~17–31 ms to <1 ms at 16k total sessions**: metadata-only deltas preserve `sessionsById` reference identity, `useAttentionCount` runs in $O(1)$ across all mounted shell components, and `pruneElicitationSubmissionsForSessions` touches only rows with live elicitations.
4. **Streaming Markdown becomes $O(L)$**: streaming a 20 KB reply over 100 ticks drops from 1,911 ms cumulative (37 ms median / 46 ms p95 per tick) to ~50–150 ms cumulative (~1–2 ms per tick), while passing unit tests for fenced code blocks, tables, lists, and reference-link fallback.
5. **Prompt submission does not block on SQLite**: `store.EnqueueUserPrompt` returns in microseconds even while the SQLite database writer is stalled inside a slow write, persists and deduplicates by `command_id` once the writer advances, drains before `CloseDatabaseWriter`, and reuses the writer's persistent connection. `TestAnInterruptDuringTheHistoryWriteWithdrawsAReadySessionsPrompt` continues to pass.
6. **Server boot/reconnect speed at 16k total (100 live) sessions**: `wireSnapshot` + `internedKeysFromSessions` drop from 1,757 ms + 1,622 ms (~3.38 s, 955 MB allocs) to <50 ms total.
7. **All tests and checks pass**: `web` (`typecheck`, `test`, `l10n`, `build`), `desktop` (`typecheck`, `test`), `go/internal/store`, `go/internal/server`, and `go/internal/daemon` pass with zero failures, and `request_review` returns clean.

## Idempotence and Recovery

All changes are additive or cleanly reversible source edits with no database schema migrations. `npm run build` in `web/` deterministically regenerates `go/internal/server/data/web/dist`. If any milestone fails validation, revert or fix within that milestone before advancing. Never modify git history or use destructive git commands.

## Artifacts and Notes

Baseline measurements captured prior to implementation (Threadripper PRO 9985WX, Linux amd64, 16,000 sessions = 100 live + 15,900 summary, 200 active conversations, 20 KB streaming Markdown over 100 ticks):

    Go server (baseline):
      wireSnapshot + jsonvalue.Marshal:  1,757 ms | 530 MB/op | 4.39M allocs | 19.1 MB raw JSON
      internedKeysFromSessions:          1,622 ms | 425 MB/op | 4.37M allocs
      viewerFeed.delta (1 row, shared):   0.47 ms | 109 KB/op |   810 allocs

    Web frontend (baseline, Vitest on Node v24.15.0):
      JSON.parse + applySnapshot:         50.6 ms median | 58.9 ms p95 (12.5 MB JSON)
      applyFrame (1 row + 200 versions):   7.3 ms median |  8.6 ms p95
      applyFrame (0 rows, metadata only):  6.9 ms median |  9.5 ms p95
      attentionCount x 4 shell mounts:     9.7 ms median | 22.3 ms p95
      DashboardView filter + sort:        10.6 ms median | 12.9 ms p95
      NotificationsView derived scans:     7.1 ms median | 10.4 ms p95
      pruneElicitationSubmissions:         3.4 ms median |  6.7 ms p95
      Streaming Markdown (0->20KB, 100t): 1,911 ms total | 36.8 ms median / 46.3 ms p95 at 20KB

## Interfaces and Dependencies

In `go/internal/server/server_viewer_wire.go`:

    func browserFeedScopeOf(snapshot *ViewerSnapshot) browserFeedScope
    func (s browserFeedScope) includes(id string) bool
    func internedKeysFromSnapshot(snapshot *ViewerSnapshot, scope browserFeedScope) (map[string]struct{}, error)

In `go/internal/server/server_handlers.go` and `server_routes.go`:

    GET /api/v1/viewer/sessions?scope=suspended|children&workspace_id=...&parent_id=...&child_kind=subagent|reviewer&q=...&limit=50&cursor=...
    Response 200 JSON:
    {
      "sessions": [ /* WireSessionRow */ ],
      "interned": { /* InternedTable */ },
      "total": 0,
      "has_more": false,
      "next_cursor": "..." /* omitted when has_more is false */
    }

In `go/internal/store/database_prompts.go` and `database_writer.go`:

    func EnqueueUserPrompt(sessionID, commandID, text string)
    func FlushUserPrompts(ctx context.Context) error

In `web/src/api/client.ts` and `web/src/api/types.ts`:

    export interface ViewerSessionsQuery {
      scope: 'suspended' | 'children';
      workspace_id?: string;
      parent_id?: string;
      child_kind?: 'subagent' | 'reviewer';
      q?: string;
      limit?: number;
      cursor?: string;
    }

    export interface ViewerSessionsPage {
      sessions: SessionRow[];
      total: number;
      has_more: boolean;
      next_cursor?: string;
    }

    export function getViewerSessions(params: ViewerSessionsQuery, signal?: AbortSignal): Promise<ViewerSessionsPage>

In `web/src/stores/useSessionStore.ts`:

    onDemandSessionsById: Record<string, ViewerSession>;
    attentionCount: number;
    ensureSessionDetail: (id: string, options?: { force?: boolean }) => Promise<ViewerSession | undefined>;
    export function selectSessionRow(state: Pick<SessionState, 'sessionsById' | 'onDemandSessionsById'>, id: string): SessionRow | undefined;

In `web/src/features/conversation/streamingMarkdown.ts`:

    export interface StreamingMarkdownSplit {
      stableBlocks: string[];
      tail: string;
    }
    export function splitStreamingMarkdownBlocks(text: string): StreamingMarkdownSplit;
