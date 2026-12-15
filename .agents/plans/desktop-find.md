# Find text on the desktop page


## Purpose / Big Picture


A reader can press Cmd+F on a Mac or Ctrl+F elsewhere to find words in the loaded page, including a conversation or expanded diff. The search box keeps focus. Enter and Shift+Enter visit results, Escape closes and returns focus. There is no network request to fetch older transcript pages. Shell input inside the terminal frame stays with the shell.


## Progress


- [x] (2026-12-15 14:58Z) Claimed #2157, checked the earlier prototype and its two open review findings. Prepared Electron regression cases.
- [x] (2026-12-15 15:02Z) Integrated the search control, rendered text matching and active result scrolling. Isolated Electron probes confirmed folded whitespace and exact preformatted spacing.
- [ ] Validate both failures and focus behavior in Electron, review and push.


## Surprises & Discoveries


The earlier Electron experiment using native page search lost input focus when a result was selected. The range prototype at `9a6e95450` kept focus but matched raw newlines and could highlight the invisible end of a single-line summary.


## Decision Log


Use browser ranges, which identify stretches of text without modifying the document, and the browser's highlight styles. Collect rendered text in document order with offsets back to the original nodes. Collapse whitespace where the browser does and preserve spacing where code is preformatted. Keep the current match visible without permanently expanding or changing the underlying transcript. Place the controls below the title bar so they cannot cover a match.


## Outcomes & Retrospective


Record final results and limits here after the Electron checks.


## Context and Orientation


The Electron menu in desktop/electron/main.ts and shortcuts in desktop/src/app/Chrome.tsx both feed commands to App.tsx. The page uses React. A FindBar component in the same window can see loaded text and scroll containers without adding a second window or a connection to the daemon. The renderer's existing canNavigate check gives dialogs and the away screen priority.


## Plan of Work


Wire Find into Edit, shortcut help and the command palette. Keep scanning separate from the control in desktop/src/app/findRenderedText.ts. Scan in short cancellable slices, group text by rendered block, and omit hidden controls, closed content and accessibility-only labels. Observe page updates while searching and preserve the selected range when earlier text changes. Scroll the selected range through nested containers. Restore temporary changes on close. Reuse translations from the prototype and update the shared catalog and embedded web build.


## Concrete Steps


From the repository root, run npm --prefix web run l10n -- --update, npm --prefix web run l10n, npm --prefix desktop run typecheck, npm --prefix desktop test, and both web and desktop builds with npm --prefix web run build and npm --prefix desktop run build. Run desktop/test/e2e/app.e2e.ts in Electron with an isolated daemon and virtual display on Linux. Run golangci-lint run ./... in go.


## Validation and Acceptance


Verify that a displayed space matches a Markdown soft break, two spaces remain distinct in code, and highlighted tokens can form one match. A word past a summary ellipsis must be visible when selected. Check result counts on updates, rapid j/k/n typing, repeated Find, forward and reverse navigation, Escape, modal priority, and collapsed disclosures. Run focused tests after fixes and submit committed changes for review.


## Idempotence and Recovery


These checks can be repeated. Use the current checkout when regenerating tracked web assets. Roll back only the Find commits if necessary. Closing the control must release observers, highlights and pending scans.


## Artifacts and Notes


The earlier implementation was removed by 104606314 and preserved in issue #2157. Its keyboard navigation siblings have since shipped.


## Interfaces and Dependencies


App.tsx invokes openFind. The scanner takes the literal query, the control to skip and a cancellation check. It returns browser ranges for the matching text. No new packages are needed.

Initial plan recorded on 2026-12-15 for #2157.
