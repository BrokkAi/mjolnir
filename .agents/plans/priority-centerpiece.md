# Priority Pane Centerpiece in Go TUI and Web UI (Slice 3, #1891)


This ExecPlan is a living document. Maintain `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` in accordance with `.agents/PLANS.md`.


## Purpose / Big Picture


Slice 1 (`#1889`) delivered Decision Cards inside the existing bottom `NotificationsPane` strip in the Go TUI and above the notification list in the Web UI. Slice 3 (`#1891`) promotes **Priority** to the primary centerpiece of both the Go TUI and React Web UI:

1. **Unified chronological Priority feed (`All` vs `Decisions only`):** Both Go TUI and Web UI merge Decision Cards, blocking forms/permissions/plan approvals, fallback prose `?`, GLiDE `!` important updates, and `×` failures into **one chronologically interleaved stream** (newest first, with deterministic tie-break: decision before notification, then ID ascending), with an **`All` / `Decisions only`** filter toggle and redundant same-session prose-`?` suppression when a session already has an open Decision Card.
2. **Go TUI single-viewport Priority centerpiece:**
   - Pins a **`Priority`** pseudo-session at row 0 of the Sessions sidebar across all workspaces (`SessionsRowPriority` — not a fake `SessionRecord`) with live badge counts.
   - Retires the cramped bottom `NotificationsPane` strip (superseding `#1806`) and the multi-pane conversation split/pinning grid in favor of one full-height right-hand main viewport showing either **Priority** (a scrolling list of cards with the active card expanded for inline Quick Reply, option highlight `Alt+1`–`Alt+9`, Q&A `Alt+q 1–9`, `Confirm`, `Go to Session`, `Dismiss` [omitted for `review_checkin`], and `Skip`) or the selected **Session**.
   - Remembers exact Priority selection, scroll offset, active filter, and unsent drafts across *Go to Session* switches and returning to `Priority`.
   - Displays a persistent **`N waiting`** indicator and jump shortcut when Sessions is minimized/narrow or while viewing a session so blocking items in other sessions are never hidden.
   - Preserves upgrade handoff compatibility (`dashboard_upgrade.go` `Layouts` + `workspace_layouts` decode), `[keys]` config compatibility, `cli/dashboard_attachment.go` generation guards (re-keyed to the single conversation slot), and `mj ui show` compatibility (collapsing legacy `--right` / `--below` cleanly into the single viewport).
3. **Web UI `#priority` centerpiece:**
   - Promotes the inbox route to **Priority** (`#priority`, keeping `#notifications` and `#notifications/<id>` working seamlessly as aliases for bookmarks and Web Push URLs), renders the unified chronological feed with `All` / `Decisions only` filter pills, handles `kind === 'review_checkin'` cards (badge + hiding `Dismiss`), and preserves filter, scroll position, and selected item across `Open Session ↗` -> Back navigation.


## Progress


- [x] (2026-12-09 15:53Z) Claimed `#1891` (`agent-in-progress`), recorded Jonathan's chronological interleaving preference on `#1891`, and completed read-only reconnaissance of `go/internal/tui`, `go/internal/cli`, and `web/src`.
- [x] (2026-12-09 16:08Z) Track B (Web UI): Implemented `#priority` centerpiece (`#notifications` alias preserved), unified chronological `priorityEntries` + `All`/`Decisions only` filter + prose-`?` dedup (preserving forms, `!`/mixed stacks, and failures), `review_checkin` badge/omitted `Dismiss`, `useRememberedScroll` save/restore (covering `#priority`, `#notifications`, and implicit default route), 30 Vitest files / 275 tests passing, rebuilt `mj-server/src/web/dist`, updated & added deterministic Playwright E2E specs (32/32 passing).
- [x] (2026-12-09 16:48Z) Track C (Go TUI & CLI): Implemented `MainView` single owner, `SessionsRowPriority{}` pinned at row 0, full-height scrolling Priority viewport (`priority.go`, `priority_view.go`, `priority_test.go`, `priority-viewport.txt`) with chronological interleaving, `All`/`Decisions only` filter, prose-`?` dedup, `review_checkin` badge/no-dismiss, persistent `N waiting` jump chip, retired bottom strip (`#1806`) and split/pin grid while preserving `Layouts` upgrade handoff, `[keys]` hidden compatibility, attachment guards, and `mj ui show`; 655 `tui` (`TZ=UTC`) and 390 `cli` tests passing.
- [ ] Asset sync (`go/scripts/sync-assets.sh`), `./go/scripts/build.sh`, full Playwright E2E, before-push review, and push to `origin/master`.


## Surprises & Discoveries


- Go TUI's `SessionsRow` is a sum type over project headings and real session indices (`go/internal/tui/lib.go:96-120`); adding a dedicated `SessionsRowPriority` variant avoids fabricating fake `SessionRecord` entries while cleanly integrating mouse hit-testing and keyboard cursor movement.
- `workspace_layouts` (SQLite migration 38) and `dashboard_upgrade.go`'s `Layouts` handoff field persist `core.ConversationLayout` trees; retiring split-grid UI keeps `core.ConversationLayout` decode/encode intact and resolves loaded multi-pane layouts down to the single focused/browse session without breaking upgrades.
- `#1806` (hidden Notifications pane size command when empty) is directly superseded by retiring the bottom `NotificationsPane` strip; `#1818` is an unrelated daemon prune-retry backend fix and stays open.


## Decision Log


- Decision: Interleave Decision Cards and ordinary notifications **chronologically** (newest first by timestamp, breaking exact-millisecond ties with Decision Card first then ID ascending), using the `All` vs `Decisions only` filter for focusing on decisions.
  Rationale: Explicit preference from Jonathan (2026-12-09), replacing separate Decision-Cards-above-notifications banding.
- Decision: Do **not** apply session-ID-only prose-`?` suppression when a session has an open Decision Card (revised in Round 1 review).
  Rationale: Session-ID-only suppression cannot distinguish a redundant prose summary from a genuine separate question raised while continuing independent work (or alongside a `reviewhost`-owned `review_checkin` card). Without causal/turn-level evidence that two items are the same request, preserving both in `All` (with `Decisions only` available as a one-key filter) prevents silently stranding real user questions; true classifier-level dedup is deferred to a follow-up issue.
- Decision: Replace the `All` / `Decisions only` accordion model with two tabs—**`Activity`** and **`Decisions`**—both rendered as **1D continuous streams of fully expanded cards** (Jonathan, 2026-12-09).
  Rationale: Mixing an ordered event stream with an emptying decision inbox inside a single accordion created overlapping scroll axes and index-fallback drift (`pin.index`). Under the two-tab model:
  - **`Activity`** is a pure 1D chronological stream of fully expanded cards (`!` updates, `?` questions/forms, `×` failures, and Decision Cards with inline Quick Reply/options).
  - **`Decisions`** is also a 1D continuous stream of fully expanded Decision Cards (with inline Quick Reply/options, NOT one-at-a-time and NOT an accordion), **grouped by session** (session header + that session's open cards), with **Previous / Next (`‹` / `›`)** navigation arrows to step smoothly through decisions.
  - Active card tracking uses pure `(sessionID, decisionID)` identity with zero index fallback, and every visible card button carries its card identity.
- Decision: Keep `#notifications` working alongside `#priority` in the Web router (`parseRoute` accepts both `#priority` and `#notifications`, including `/<id>` origins; Web Push URL `/#notifications` continues routing directly to the Priority view).
  Rationale: Zero breakage for existing browser bookmarks, service-worker push payloads, and in-flight sessions during upgrade.


## Concrete Steps & Verification


1. **Web UI (`web/`):**
   - `web/src/api/types.ts`: add `kind?: 'review_checkin'`, `review_root?: string`, `review_round?: number` on `DecisionCard`.
   - `web/src/stores/useUiStore.ts`, `routeMeta.ts`, `NavContent.tsx`, `BottomNav.tsx`, `MobileHeader.tsx`, `RouteOutlet.tsx`, `AppShell.tsx`: promote `#priority` (accepting `#notifications` alias), label nav item `Priority`, persist `priorityFilter: 'all' | 'decisions'` and `priorityScrollTop: number` in `useUiStore`, save/restore `AppShell` scrollport on Priority <-> Conversation navigation.
   - `web/src/features/notifications/notificationsLogic.ts`, `NotificationsView.tsx`, `DecisionCardItem.tsx`: build unified chronological `priorityEntries(...)` with prose-`?` dedup, render `All (N)` / `Decisions only (D)` filter pills, render `Review check-in · Round N` badge and hide `Dismiss` on `kind === 'review_checkin'`.
   - Update Vitest tests (`decisions.test.tsx`, `notifications.test.tsx`, `stores.test.ts`, etc.), run `npm run typecheck`, `npm test`, `npm run build`.
2. **Go TUI & CLI (`go/internal/tui/` & `go/internal/cli/`):**
   - `lib.go`, `dashboard_sessions.go`, `dashboard_workspaces.go`, `dashboard_input.go`: add `SessionsRowPriority{}` pinned at row 0 of Sessions sidebar with live badge count; track `viewingPriority bool` and remembered Priority cursor/scroll/filter across `Go to Session` switches.
   - `combined.go`, `dashboard_conversation.go`, `actions.go`, `render.go`: replace the bottom `NotificationsPane` strip and multi-pane split/pinning grid with a single main viewport (`Priority` or `Session`); collapse loaded multi-pane `ConversationLayout`s cleanly to one pane; keep `[keys]` config fields silently accepted; add persistent `N waiting` indicator + jump key when viewing a session or when Sessions sidebar is hidden/narrow.
   - `notifications_pane.go`, `decision_cards.go`: render scrolling Priority card list in the full main viewport (active card expanded, adjacent cards visible & clickable/scrollable), chronological interleaving + `All`/`Decisions only` filter + prose-`?` dedup, and `Review check-in (round N)` badge + hidden/disallowed `Dismiss` for `card.IsReviewCheckin()`.
   - `cli/dashboard*.go`, `cli/ui_command.go`: keep `dashboard_attachment.go` generation guards for the single active slot, keep `dashboard_upgrade.go` `Layouts` handoff compatible, and collapse legacy `mj ui show --right`/`--below` cleanly into showing the session in the single viewport.
   - Update TUI/CLI tests & regenerate affected `TZ=UTC` golden files; verify every golden diff carefully.
3. **Integrated verification:**
   - `./go/scripts/sync-assets.sh`, `gofmt`, `fmacheck`, `go vet`, `./go/scripts/build.sh`, `TZ=UTC` TUI & CLI tests, Web Vitest, `tests/e2e/web` node unit + Playwright deterministic E2E.


## Outcomes & Retrospective


*(Updated upon completion.)*
