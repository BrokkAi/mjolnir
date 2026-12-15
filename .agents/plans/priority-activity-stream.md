# Show individual summaries in Priority Activity

Maintain this living plan under `.agents/PLANS.md`.

## Purpose / Big Picture

A person watching several agents should see each update arrive at the bottom of Activity. For sessions A and B reporting in order A1, A2, B1, A3, show four summaries with titles over A1, B1 and A3. The Activity count measures new events since the dashboard last showed Activity. The separate Decisions tab continues to show every open decision and live question.

## Progress

- [x] (2026-12-15 04:18Z) Located the two renderers, stack entries and existing counts.
- [x] (2026-12-15 04:27Z) Project the stream, keep actions attached to each event and follow the newest summary.
- [x] (2026-12-15 04:27Z) Track viewed events independently of session reads in each client.
- [x] (2026-12-15 04:33Z) Exercise terminal fixtures, browser interactions and desktop builds.
- [x] (2026-12-15 04:42Z) Keep discarded events out of Activity when newer items disappear and open Activity from an unread badge.

## Surprises & Discoveries

The desktop app loads the browser's NotificationsView directly. The terminal already supports compact previews, but selects only one message in each published session stack. The daemon removes notifications on read, dismissal and resolution.

## Decision Log

On 2026-12-15 Codex chose the existing live Priority sources and client-local view state. The request concerns presentation and a dashboard count. The daemon's conversation receipts would actually remove messages when someone looked at Activity. Preserve existing notification lifetimes, including dismissal, muting and answering. Limit the displayed Activity stream to its latest 1000 events across all sessions. Keep Decisions independent so an old open request remains answerable. A new dashboard starts with no Activity visits. Use event identities to recognize republication and late arrivals even at equal timestamps.

Review on 2026-12-15 confirmed that dismissing Important updates advances the read receipt in go/internal/daemon/daemon_actions.go. Retaining withdrawn notifications would undo dismissals, and go/internal/server/server_handlers.go only serves text for a current card. Keep the existing removal rules. Use the recorded failure generation, or track the observed start of a failure when no generation is published. Route clicks on a badge showing unseen Activity to that tab.

## Outcomes & Retrospective

The terminal render fixtures and shared React tests cover compact summaries, event limits, grouping and badge behavior. A Chromium fixture verified the header sequence and live Activity count. Expanding a long item at the bottom initially scrolled past its start. Clicking an item now pauses automatic scrolling, and the same fixture preserved the clicked header position.

## Context and Orientation

The daemon, Mjolnir's background service, publishes one NotificationCard per session in go/internal/wiretypes/runtime_feed.go. Its entries identify completed messages by ordinal (a sequence number within one session) and have completion times. A live form has its own request ID and raise time. Decision Cards have separate IDs. go/internal/tui/priority.go builds the terminal streams. web/src/features/notifications/NotificationsView.tsx serves both the browser and desktop/src/app/Pages.tsx.

## Plan of Work

First, expand each notification into its own timed items in go/internal/tui/priority.go and web/src/features/notifications/notificationsLogic.ts. Merge with visible decisions and failures, sort deterministically and take the newest 1000 before comparing neighbors. Key reads, selection and scroll by event. In go/internal/tui/priority_cards.go, go/internal/tui/priority_view.go and the shared React notification components draw one session header per consecutive run. Keep controls on their owning event. Verify with an interleaved fixture and a live append.

Second, track the identities seen on an Activity visit, refreshing them as events arrive while it stays visible. Use go/internal/tui/notifications_pane.go and the shared web stores for the counts. The terminal sidebar splits unseen events into decisions and other updates. The Decisions tab counts all requests still open. Verify the count stays zero live, increments away and resets on return.

## Concrete Steps

Run from the repository root with Go and Node from mise.toml. Install dependencies with npm ci in web and desktop if absent. Run the following and expect successful exits.

    go/scripts/go-dev test ./internal/tui
    (cd go && golangci-lint run ./...)
    npm --prefix web run typecheck
    npm --prefix web test
    npm --prefix desktop run typecheck
    npm --prefix desktop test

## Validation and Acceptance

Compare full terminal render fixtures and shared browser view tests. Check the A1, A2, B1, A3 example, equal times, a new arrival under the same session, and 1001 events. The oldest disappears and the new first row has a header. Switching to Decisions leaves Activity counting additions and returning to Activity clears only its badge. Use isolated test data. Any manual binary run must clear MJ_CONFIG_DIR, MJ_DATA_DIR and MJ_SESSION_ID and use --instance priority-stream-test. Stop that test daemon after use.

## Idempotence and Recovery

The projection is rebuilt from the published state. Repeating a frame or receiving the same data twice must keep event count and identity stable. Remember only the identities of discarded events that are still being published. This keeps a dismissal from returning them to Activity and leaves room for a late arrival with an older timestamp. Tests use fixtures and can be rerun independently. No database migration or live installation is involved.

## Artifacts and Notes

The terminal golden checks, 112 notification and Activity tracking tests, five navigation tests, 35 desktop tests and both production builds passed. Both clients tested removing the newest of 1001 equal-time events after viewing. This leaves 999 events, zero unseen and open decisions available in Decisions. Earlier terminal design context comes from Priority Dashboard session 2b8b86079aba42b9f672c7629c9f364c, messages 2726, 6767 and 8121 (adjacent titles, newest at bottom and five wrapped lines).

## Interfaces and Dependencies

Reuse existing daemon messages. Add optional created_at_ms to ViewerLaunchFailure in go/internal/server/server_viewer_types.go and web/src/api/types.ts, supplied by go/internal/daemon/server_runtime_run.go when a failure is recorded, so it sorts alongside other events. Use the existing terminal priorityCardKey and React PriorityEntry identifiers to preserve item identity across updates. Read message text using the existing notification message selectors. No new dependencies are needed.

Plan updated on 2026-12-15 after the first terminal and browser tests. Launch failure alerts needed a timestamp to join the shared display order.

Revised 2026-12-15 after checking the limit against dismissals and late arrivals. Simply slicing a shrinking list can bring back old entries. A timestamp cutoff also hides new failures on sessions with older last activity. Track discarded identities while published and group adjacent launch failures using the same session rule.
