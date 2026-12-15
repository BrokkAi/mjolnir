# Navigate desktop conversations from the keyboard

Maintain this ExecPlan in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

A person supervising several sessions can switch back to a recent session, work in two panes and send a reply before advancing to the next item in Priority. The existing shortcuts dialog and command palette should teach these controls. The tray branch is independent of this work.

## Progress

- [x] (2026-12-15 03:52Z) Checked the existing shortcuts, Priority ordering, composer submission and pane ownership. Returned to master at f5f4f1fbc with the owner's approval.
- [x] (2026-12-15 04:03Z) Integrated recent sessions, shortcut help, split controls and the first Find implementation. Verified split focus, draft retention and resizing in Electron.
- [x] (2026-12-15 04:08Z) Replaced native Find. Verified that typing shortcut letters after the first match keeps them in the search box. Matched Go phrases spanning syntax colors in an expanded diff.
- [x] (2026-12-15 04:03Z) Connected Send & Next to accepted sends and Priority. Verified a refused send, delayed acceptance, routing to a decision and routing to another conversation.
- [x] (2026-12-15 04:08Z) Verified the integrated build with simulated sessions under a virtual Linux display and submitted it for review.
- [x] (2026-12-15 04:11Z) Rechecked search during page updates and on initial focus. Two independent Electron runs passed with an isolated daemon.
- [x] (2026-12-15 04:14Z) Checked native disclosure controls and dialogs with an isolated daemon.
- [x] (2026-12-15 04:20Z) Separated Find at the owner's request and opened [#2157](https://github.com/BrokkAi/mjolnir/issues/2157) for the remaining search work.
- [x] (2026-12-15 04:24Z) Confirmed the keyboard controls without Find in Electron. Handled held Enter, protected local attachments when cycling and shared the Activity destination logic with Send & Next.
- [x] (2026-12-15 04:29Z) Verified held-key behavior, attachment protection, Resume and stored history in Electron. Preserved the Priority return route and restored keyboard focus when no item opens.
- [x] (2026-12-15 04:42Z) Preserved the full split destination and applied the same rule to direct links and Activity when the main pane opens the split session.
- [x] (2026-12-15 04:45Z) Verified both ways of opening a Priority conversation in the split, moving focus with F6, and reopening from Activity. Protected unsent files in either pane on return to Priority.
- [x] (2026-12-15 14:04Z) Reproduced two timing issues in Electron. Kept the decision target through repeated Enter events and retried focus when session details make the composer writable, provided the pane still owns focus.
- [x] (2026-12-15 14:11Z) Reproduced Escape failing to cancel navigation during a delayed send. Shared the same input listener across the wait for acceptance and the wait for a decision. A fresh key cancels only the jump. The daemon can still accept the message.
- [x] (2026-12-15 14:17Z) Reproduced an old send overwriting a saved follow-up after a round trip with Ctrl+Tab. Moved the edit identity to the draft queue. The 50 composer and queue tests passed, including repeated text, sign-out and delayed reads.
- [x] (2026-12-15 14:24Z) Confirmed both follow-up preservation and unchanged draft clearing in Electron. Removed delayed pane focus, shared the focus rules between both send buttons, and checked that sending only a file leaves saved text intact. All 55 composer and draft queue tests passed.
- [x] (2026-12-15 14:27Z) Verified that F6 respects a subsequent click and a delayed ordinary send leaves focus on the other pane. Consumed Enter in the command palette and confirmed both drafts remained unchanged in Electron. Tested that a dropped file and a file chosen with the picker both stay attached when a prior send finishes.

## Surprises & Discoveries

The shared Composer already sends on Ctrl+Shift+Enter because it checks the control key before Shift. Its completion handler normally focuses the text box. A delayed reply therefore needs to respect later edits and navigation. The transcript renders loaded rows, and older pages and collapsed details need to be opened before the browser can search them.

In Electron 45 the native page search can move focus from the React search box to the document body on a hit. The first live test found eight matches but Enter could not advance. Restoring the input after each result still lost letters during a typing probe. This matters because single letters can also trigger desktop shortcuts.

## Decision Log

On 2026-12-15 the desktop team chose Ctrl+Tab for recent sessions on every platform, leaving numbered shortcuts to decision cards. F6 moves between split conversations. Keep terminal control keys in the shell.

On 2026-12-15 the owner chose to ship navigation separately from Cmd/Ctrl+F. The prototype at `9a6e95450` searched rendered text with browser ranges. Review identified matches hidden behind ellipses and missed phrases across Markdown line breaks. Issue #2157 preserves the implementation, test references and experiments. Find is outside the scope of this delivery.

Use the same newest-first ordering as Priority for Send & Next. Advance only on acceptance, skipping the sending session. An existing split target should get keyboard focus and retain its draft. Leave ordinary web and desktop Send behavior in place.

One press of Enter can reach more than one composer as a held key repeats. Ignore repetitions that would submit a prompt or accept a command. The shared `priorityDestination` helper routes suspended sessions to Resume and stopped sessions with history to their stored conversations. When a pane has local file attachments, Ctrl+Tab can still focus the other pane. Keep temporarily blocked replacements in the visit order.

Keep accepted notification dismissals in the session store so they outlive the Priority screen while the daemon is publishing its next update. Both Activity and Send & Next read `selectPriorityEntries` from that store. Preserve the Priority route when opening the main conversation so the reader can return to the queue.

The owner chose the same return behavior for the second pane. Store its conversation route in the desktop store, deriving the session ID for rendering, focus and transcript subscriptions. This lets a visible session gain a Priority button without remounting the composer. When Activity or browser history opens the same session in the main pane, close the redundant split as part of following that route.

Returning to Priority removes both message boxes. Keep the conversations open if either has local attachments. When the daemon accepts Send & Next, only the sending pane's files have been delivered, so check the other pane before replacing the page.

A composer can disappear and reopen while a send is pending. Its old local state cannot tell whether the reader typed a new draft, even one with identical text. Put the edit identity and the decision to clear the sent draft in the existing per-session draft queue. The active composer must reflect an accepted clear when the draft is unchanged. An edit in the reopened composer must survive both the response and another reopen.

Only clear nonempty text that matches the submitted message and its edit identity. A file sent while a saved draft is loading cannot clear that draft. Commit the pane switch before moving focus, removing the delayed focus request that could override a later click. Both Send and Send & Next must respect focus changes during a delayed response.

## Outcomes & Retrospective

The web and desktop test suites, localization checks, both typechecks and builds, the Go server compile check and Go lint passed. Electron checks with an isolated simulated service covered held Ctrl+Tab in both directions, moving focus to a pane as it loads, draft retention, dragging the divider and resizing with keys. Send & Next stayed in the current conversation when the queue was empty.

In Electron on Linux, delaying the Decisions page in a copy of the built app reproduced a jump to the wrong card when Enter repeated. After the fix both the held and released cases opened the requested card. F6 handed focus to a newly writable message box only when focus stayed on its pane. Back and direct links preserved the same composer, draft and attachment when moving a split conversation to the main pane.

## Context and Orientation

`desktop/src/app/App.tsx` routes keyboard and native menu commands. `desktop/src/app/Chrome.tsx` lists shortcuts and palette actions. The main conversation is a route in the shared web UI store, and `desktop/src/app/store.ts` holds the second pane and saved layout. The renderer is the browser page running the app. `desktop/electron/preload.ts` exposes a restricted interface to Electron's main process, which owns the native window. The daemon is the background service that accepts messages and publishes session state.

## Plan of Work

First, add recent-session navigation in `desktop/src/app/sessionNavigation.ts` using the two existing stores. Replace the fixed split bar with a focusable divider. Verify focus, tab order, resizing and shortcut help in Electron.

Second, make `web/src/features/conversation/Composer.tsx` optionally call the desktop after an accepted submission. `desktop/src/app/Conversation.tsx` supplies the desktop behavior, using `priorityEntries` from `web/src/features/notifications/notificationsLogic.ts` and the same navigation function as recent-session switching. Confirm that declined sends and editing during delivery never advance. Translate each new label and refresh the Go program's embedded web viewer.

## Concrete Steps

From the repository root, with Node 24, installed web and desktop dependencies and the Go development tools available, run the following.

    npm --prefix web run l10n -- --update
    npm --prefix web run l10n
    npm --prefix web run typecheck
    npm --prefix desktop run typecheck
    npm --prefix desktop test
    npm --prefix web test
    npm --prefix web run build
    npm --prefix desktop run build
    cd desktop && MJ_BIN=/absolute/path/to/mj xvfb-run -a node --test test/e2e/app.e2e.ts
    cd ..
    go/scripts/go-dev test -run '^$' ./internal/server
    (cd go && golangci-lint run ./...)

## Validation and Acceptance

Expect successful checks. In Electron with three live sessions, visit each and use Ctrl+Tab to go back, then cycle in reverse with Shift held. Open a split with Cmd/Ctrl+backslash, use F6, and drag the divider or focus it and use the arrow keys. Both drafts must survive. Cmd/Ctrl+Shift+Enter should submit once, wait for acceptance, then open the next waiting item. Exercise rejection and the empty queue. The browser viewer should keep its existing send behavior.

Test both replacing the second conversation and advancing to a conversation already there. Its Priority return button should survive F6 and the main URL should stay unchanged. Return to Activity and reopen the same conversation. Only one pane should show it.

## Idempotence and Recovery

The checks can be repeated. Rebuild the embedded web assets from source after edits, keep the parked branch untouched and use isolated test sessions. A failed send leaves the original draft available. Revert only these commits if a regression requires rollback.

## Artifacts and Notes

Keep the live Electron checks isolated from user sessions and record their results here. No additional runtime packages are needed.

## Interfaces and Dependencies

Use React and the existing stores. The shell calls `cycleRecentSession(reverse)`, `focusOtherPane()` and `activateSession(id)`. Keep the composer callback optional and use the existing dispatchAction response for acceptance.

Initial plan recorded on 2026-12-15 to coordinate separate keyboard, find and composer changes. Revised the same day to separate Find after testing and review.
