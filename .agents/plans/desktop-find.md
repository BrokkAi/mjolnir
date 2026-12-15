# Find text on the desktop page


## Purpose / Big Picture


A reader can press Cmd+F on a Mac or Ctrl+F elsewhere to find words in the loaded page, including a conversation or expanded diff. The search box keeps focus. Enter and Shift+Enter visit results, Escape closes and returns focus. There is no network request to fetch older transcript pages. Shell input inside the terminal frame stays with the shell.


## Progress


- [x] (2026-12-15 14:58Z) Claimed #2157, checked the earlier prototype and its two open review findings. Prepared Electron regression cases.
- [x] (2026-12-15 15:02Z) Integrated the search control, rendered text matching and active result scrolling. Isolated Electron probes confirmed folded whitespace and exact preformatted spacing.
- [x] (2026-12-15 15:03Z) Validated the whitespace, clipped match and focus cases in Electron, including an expanded Go diff.
- [x] (2026-12-15 15:06Z) Addressed the review finding about a disappearing selection. Scan long paragraphs by joining text once per block and keep contiguous words in a single mapping when spacing is already correct.
- [x] (2026-12-15 15:09Z) Moved highlight preparation into the same cancellable search pass. Publish the completed highlight only if the query is still current.
- [x] (2026-12-15 15:17Z) Rescan on resize and scroll the active result into view through horizontally clipped rows and vertically clipped previews.
- [x] (2026-12-15 15:21Z) Keep all scroll positions after closing Find. Recheck the active result after reflow and discard scans interrupted by removal of the current traversal node.
- [x] (2026-12-15 15:26Z) Preserve the selected text offsets through in-place replacements and observe the active pane for resizing independently of the window.
- [x] (2026-12-15 15:42Z) Pause the selected transcript through its own scroll controller and restore ellipses when labels naturally return to the start.
- [x] (2026-12-15 15:48Z) End Find scrolling on explicit resume. Observe scrolling viewports without treating ordinary growth of clipped messages as a resize.
- [x] (2026-12-15 15:51Z) Drop the selection when its occurrence disappears. Leave the remaining matches highlighted for explicit navigation. Preserve automatic tall-reply disclosure behavior separately from Find's pause.
- [x] (2026-12-15 16:04Z) Adopt one scroll per Find action. Remove automatic recentering, validate the hit before pausing and handle Escape after focus moves into the page.
- [x] (2026-12-15 16:07Z) Refresh saved offsets when a live match moves. Check the source text before using a result from a scan that yielded while messages were changing.
- [x] (2026-12-15 16:10Z) Validate and apply each requested selection in the search loop. A stale candidate leaves the action pending for the next scan. Appended text outside a hit no longer invalidates it.
- [x] (2026-12-15 17:35Z) Exclude sidebar relative timestamps and recheck visibility before consuming a Find action.
- [x] (2026-12-15 17:38Z) Account for sticky bars when revealing a match. A scrolled sidebar could hide a whole title behind the group header even though its text was inside the scroll container.


## Surprises & Discoveries


The earlier Electron experiment using native page search lost input focus when a result was selected. The range prototype at `9a6e95450` kept focus but matched raw newlines and could highlight the invisible end of a single-line summary.


## Decision Log


Use browser ranges, which identify stretches of text without modifying the document, and the browser's highlight styles. Collect rendered text in document order with offsets back to the original nodes. Collapse whitespace where the browser does and preserve spacing where code is preformatted. Keep the current match visible without permanently expanding or changing the underlying transcript. Place the controls below the title bar so they cannot cover a match.

Keep the page where Find scrolled it, including clipped labels and previews. Resetting those offsets on close hid the located text. Restore keyboard focus without moving the page. Reuse the search loop when the window resizes because a layout breakpoint can change visible labels or move the same match off screen.

Use the browser's live range for text edits that shift a match. Save the endpoints of just the selected result because replacing a text node's value can collapse that range.

Selecting a transcript hit pauses that transcript's automatic scrolling and read receipts, even if the hit is already visible. The existing reading pause survives Escape and a scroll near the bottom. Jump to bottom or Send resumes following. A label keeps its position after Escape and gets its ellipsis back when its own scroll offset returns to zero.

The reader chose one scroll per Find action. Observing layout changes pulled readers back to an old hit when a code block grew. Typing a query or stepping to a match now reveals a valid hit once. Rescans update highlights and counts only. A resize can move the hit out of view. A first hit that arrives after an empty search waits for Enter.

Automatic replacement could unexpectedly pause the other conversation in a split. When the selected occurrence disappears, show 0 of N and clear the active highlight. Enter selects the first remaining match and Shift+Enter selects the last. A live update alone cannot transfer the reading pause to another pane.

The session list hides relative timestamps on hover. Exclude only those timestamps so the count stays stable as the pointer moves. Keep session titles, snippets and other pages searchable. A responsive label that disappears during a scan leaves the action pending for the next scan.


## Outcomes & Retrospective


The Electron test passed with an isolated daemon under a virtual display on Linux. It includes rendered fixtures for Markdown, code, hidden labels, closed disclosures and clipped text. A separate expanded Go diff check found phrases across tokens generated by the syntax highlighter. The scanner covers the loaded page, leaving unloaded history, collapsed bodies and terminal frames out of the count.


## Context and Orientation


The Electron menu in desktop/electron/main.ts and shortcuts in desktop/src/app/Chrome.tsx both feed commands to App.tsx. The page uses React. A FindBar component in the same window can see loaded text and scroll containers without adding a second window or a connection to the daemon. The renderer's existing canNavigate check gives dialogs and the away screen priority.


## Plan of Work


Wire Find into Edit, shortcut help and the command palette. Keep scanning separate from the control in desktop/src/app/findRenderedText.ts. Scan in short cancellable slices, group text by rendered block, and omit hidden controls, closed content and accessibility-only labels. Observe page updates while searching and preserve the selected range when earlier text changes. Scroll the selected range through nested containers. Reuse translations from the prototype and update the shared catalog and embedded web build.


## Concrete Steps


From the repository root, run npm --prefix web run l10n -- --update, npm --prefix web run l10n, npm --prefix desktop run typecheck, npm --prefix desktop test, and both web and desktop builds with npm --prefix web run build and npm --prefix desktop run build. Run desktop/test/e2e/app.e2e.ts in Electron with an isolated daemon and virtual display on Linux. Run golangci-lint run ./... in go.


## Validation and Acceptance


Verify that a displayed space matches a Markdown soft break, two spaces remain distinct in code, and highlighted tokens can form one match. A word past a summary ellipsis must be visible when selected. Check result counts on updates, rapid j/k/n typing, repeated Find, forward and reverse navigation, Escape, modal priority, and collapsed disclosures. Run focused tests after fixes and submit committed changes for review.


## Idempotence and Recovery


These checks can be repeated. Use the current checkout when regenerating tracked web assets. Roll back only the Find commits if necessary. Closing the control must release observers, highlights and pending scans.


## Artifacts and Notes


The earlier implementation was removed by 104606314 and preserved in issue #2157. Its keyboard navigation siblings have since shipped.


## Interfaces and Dependencies


App.tsx invokes openFind. The scanner takes the literal query, the control to skip, a cancellation check and a callback. The callback receives each browser range and a way to check whether the text is still current. No new packages are needed.

Initial plan recorded on 2026-12-15 for #2157.
