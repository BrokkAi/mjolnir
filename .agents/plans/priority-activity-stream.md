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
- [x] (2026-12-15 14:13Z) Project terminal events into visible rows once and use the same event identities for pointer and keyboard actions.
- [x] (2026-12-15 14:32Z) Start keyboard movement in the visible feed, route the update count to Activity and verify browser scrolling with a delayed message.
- [x] (2026-12-15 15:28Z) Append new events in the order the dashboard receives them. Check that old timestamps do not move an arrival above existing events and that opening a session from the bottom preserves live following on return.
- [x] (2026-12-15 15:48Z) Keep tabs reachable, preserve severity on continuations and session actions on failures, and check the decision shortcut across a batched replacement.

## Surprises & Discoveries

The desktop app loads the browser's NotificationsView directly. The terminal already supports compact previews, but selects only one message in each published session stack. The daemon removes notifications on read, dismissal and resolution.

## Decision Log

On 2026-12-15 Codex chose the existing live Priority sources and client-local view state. The request concerns presentation and a dashboard count. The daemon's conversation receipts would actually remove messages when someone looked at Activity. Preserve existing notification lifetimes, including dismissal, muting and answering. Limit the displayed Activity stream to its latest 1000 events across all sessions. Keep Decisions independent so an old open request remains answerable. A new dashboard starts with no Activity visits. Use event identities to recognize republication and late arrivals even at equal timestamps.

Review on 2026-12-15 confirmed that dismissing Important updates advances the read receipt in go/internal/daemon/daemon_actions.go. Retaining withdrawn notifications would undo dismissals, and go/internal/server/server_handlers.go only serves text for a current card. Keep the existing removal rules. Use the recorded failure generation, or track the observed start of a failure when no generation is published. Route clicks on a badge showing unseen Activity to that tab.

During the design check-in the user asked for a model of events with a display projection and input mapped back to events. The ordered list of NotificationEntry values already represents the events. Keep that list in order. Resolve keyboard actions by the selected event key and map pointer coordinates to the same keys using the visible portions of each event's laid-out rows. A heading is optional presentation. Use the first visible event to identify a session in the terminal panel border if its heading has scrolled away. Preserve dedicated controls, drag selection and inline form gestures.

## Outcomes & Retrospective

The terminal render fixtures and shared React tests cover compact summaries, event limits, grouping and badge behavior. A Chromium fixture verified the header sequence and live Activity count. Expanding a long item at the bottom initially scrolled past its start. Ordinary clicks at the bottom now keep following new arrivals. When a person expands an item, check the scroll position once the content is ready. Chromium kept the clicked summary in place even when a long message arrived after a delay. Collapsing back to the bottom resumed following.

Chromium at 1200 and 390 pixels wide verified that the tabs stayed visible at the bottom and that direct mouse clicks on Read and Hide kept the feed there. Browser automation that first scrolled a control into view changed the result. A trace showed the scroll position changing before the pointer went down. Use mouse coordinates on visible controls to test following, and a wheel gesture to test a deliberate scroll away.

## Context and Orientation

The daemon, Mjolnir's background service, publishes one NotificationCard per session in go/internal/wiretypes/runtime_feed.go. Its entries identify completed messages by ordinal (a sequence number within one session) and have completion times. A live form has its own request ID and raise time. Decision Cards have separate IDs. go/internal/tui/priority.go builds the terminal streams. web/src/features/notifications/NotificationsView.tsx serves both the browser and desktop/src/app/Pages.tsx.

## Plan of Work

First, expand each notification into its own events in go/internal/tui/priority.go and web/src/features/notifications/notificationsLogic.ts. Include visible decisions and failures. Seed the queue from the first snapshot. On each update keep surviving events in place, refresh their contents and append new arrivals. Drop events from the front above 1000 before comparing neighbors. Key reads, selection and scroll by event. In go/internal/tui/priority_cards.go, go/internal/tui/priority_view.go and the shared React notification components draw one session header per consecutive run. Keep controls on their owning event. Verify with an interleaved fixture and a live append.

Second, track the identities seen on an Activity visit, refreshing them as events arrive while it stays visible. Use go/internal/tui/notifications_pane.go and the shared web stores for the counts. The terminal sidebar shows one count for all unseen events. It opens Activity. The separate decision preview opens Decisions. The Decisions tab counts all requests still open. Verify the count stays zero live, increments away and resets on return.

Third, remove the selected-first copy of the terminal event list and the special selection controls for headerless cards. In go/internal/tui/priority_view.go project the laid-out event spans into the visible rectangle. Use this mapping in component_events.go when routing clicks. Verify that a continuation can be opened after scrolling or resizing and that expanding an event leaves the order and target of its neighbors intact. Exercise the message reader starting with no selection and verify that all visible summaries appear.

Keep the desktop Send & Next shortcut added upstream in 42329f405 independent of Activity history. Scan the current actionable events from newest to oldest, skipping the current session and launch alerts. Preserve direct decision targets, conversation and resume destinations, and the session store's accepted dismissals. Verify that an open decision can still be reached after its summary leaves Activity.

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

The dashboard owns a FIFO queue. Repeating a frame or receiving the same data twice must keep event order, count and identity stable. The queue remembers which published events it already processed, including those dropped from the front. Test a filled queue receiving a failure from a previously idle session, followed by an update with an older timestamp. Both must append, including while Activity is closed. No database migration or live installation is involved.

## Artifacts and Notes

Both production builds passed. Of 574 web tests, one expected an older event to be inserted above a retained event. After updating the fixture for FIFO, all 72 tests in that file passed. All 41 desktop tests passed. Chromium showed a failure from an idle session below 24 existing summaries, followed by a delayed completion with an even older timestamp. Returning to Activity from a session preserved both the live bottom and a position scrolled up in the feed in separate runs.

Terminal fixtures covered scrolling, resizing, selecting a continuation and loading three summaries while Activity stayed collapsed. Both clients tested removing the newest of 1001 equal-time events after viewing. This leaves 999 events, zero unseen and open decisions available in Decisions. Earlier terminal design context comes from Priority Dashboard session 2b8b86079aba42b9f672c7629c9f364c, messages 2726, 6767 and 8121 (adjacent titles, newest at bottom and five wrapped lines).

## Interfaces and Dependencies

Reuse existing daemon messages. Add optional created_at_ms to ViewerLaunchFailure in go/internal/server/server_viewer_types.go and web/src/api/types.ts, supplied by go/internal/daemon/server_runtime_run.go when a failure is recorded, so it sorts alongside other events. Use the existing terminal priorityCardKey and React PriorityEntry identifiers to preserve item identity across updates. Read message text using the existing notification message selectors. No new dependencies are needed.

Plan updated on 2026-12-15 after the first terminal and browser tests. Launch failure alerts needed a timestamp to join the shared display order.

Revised 2026-12-15 after checking the limit against dismissals and late arrivals. Simply slicing a shrinking list can bring back old entries. A timestamp cutoff also hides new failures on sessions with older last activity. Track discarded identities while published and group adjacent launch failures using the same session rule.

Revised 2026-12-15 after the review check-in. Moving the selected event to the front for actions and registering different controls based on header visibility made input depend on presentation. Both inputs should name an event in the same ordered list. When no collapsed selection is visible, start keyboard navigation with a visible event in the requested direction.

Revised 2026-12-15 after checking long runs and older messages. Use existing card or session recency to order a completion or form without a timestamp. Its age remains unknown because the session may have changed since the question was asked. A failure has its own label and identity even when the session has an outstanding message. The shared React view keeps each event under one stable key when runs join or split. It uses the first visible event to show the session name after the heading scrolls away.

On 2026-12-15 the user clarified that Activity is a FIFO queue from the dashboard's perspective. Historical timestamps help order the initial snapshot and events received together. No later arrival can overtake a retained event. A failure notice joins the tail when the client sees it. In the shared web and desktop view, following the bottom survives opening a session and going Back. A person reading older summaries keeps their position.

Revised 2026-12-15 after testing input across publication boundaries and reviewing long runs. The session heading identifies a run. Each summary keeps its own severity, and a failure offers session actions even when another event owns Dismiss. Keep the Priority tabs in view while following the feed. Bind the terminal Alt+Q shortcut to the decision that armed it so a replacement decision cannot inherit the next digit.

Revised 2026-12-15 after reproducing a failure followed by a completion in a single dashboard drain. A watch publishes its latest value, but a dashboard can already have accepted an earlier value when the watch changes again. Preserve each value returned by NextReady in order. Group the fields of each runtime snapshot and reconcile Activity before the next snapshot. Keep drawing paced independently. The dashboard cannot reconstruct the order of changes that the source combined before the dashboard observed them.

On 2026-12-15 the user clarified that unmuting should show new events only. Muting removes the session's summaries and frees their places in the queue. The daemon suppresses notification cards while muted, so the first unmuted publication identifies historical events, including any that arrived while muted. Exclude those identities from the queue and unseen count. Test unmuting at capacity with previously discarded, retained and newly published summaries. Then deliver a new completion and verify that only that completion joins the tail. Keep required review check-ins available.

The mute write only changes a flag. The first unmuted snapshot can also contain a completion after that write. The dashboard has no ordering signal within the snapshot, so the client uses the whole snapshot as its baseline. Apply locally accepted dismissals before counting the 1,000 slots. An incoming event can use a dismissed event's place immediately, even before the daemon removes it.

Activity controls summary order, retention and seen state. Send & Next uses the full set of pending work because dropping a summary leaves its underlying task open. In the terminal, match a pending dismissal to its target so dismissing a message keeps a separate failure in its original position.

On 2026-12-15 the user chose to keep only the Activity and Decisions counts on desktop and web. Remove the independent “awaiting you” total from the heading. It counted muted launch failures even when both tabs were empty. Test that a muted launch leaves the view caught up and that reading Activity leaves open decisions counted.

Use the same tab labels for navigation from empty views. Retained summaries determine whether there is anything to display, and only unseen events contribute to the Activity badge. The terminal shortcut hint can point to previously viewed updates without saying they need attention. Within one incoming batch, launch failures with a published timestamp sort alongside other timestamped events. Failures with no occurrence time follow them.

The terminal records a visit only when the layout has space for the Activity stream. Record the visit before drawing any counts in that frame so the sidebar and tab agree. In Electron use the same unseen count for the title bell, status bar and numeric dock badge. The operating system's individual notifications still follow the sessions that need attention.

On the web, keep the queue above the language-specific view, as on desktop. A language change retains the feed while signing out resets it. An inherited waiting status can be published without a card when a child owns the actual question. A browser reproduction showed that after such a status cleared and returned, the row was present but counted as already seen. Reuse the existing observation of status changes for those rows. A shared session heading in the terminal still leaves each summary's own marker visible, including the question mark for a form.
