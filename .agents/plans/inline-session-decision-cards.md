# In-Session Decision Cards (TUI Deck Strip + Web Live Transcript Cards)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan is maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

When an agent proposes a Decision Card (`propose_decision`, including a bespoke Round-3/6/9 review check-in card), the card previously appeared only in the **Priority** view (two clicks or a view switch away from the active conversation). An operator reading or steering a session could neither see that a decision was waiting on that session nor answer it without leaving the conversation.

After this change:

1. **In the Web UI (`web/` + `go/internal/client/transcript.go`):** Any open Decision Card belonging to the viewed session renders live inside the conversation transcript (`TranscriptFeed.tsx`) using the shared `DecisionCardItem` component (`embedded` mode). When the card was created by a visible `propose_decision` tool call in the current transcript window, the live card anchors directly beneath that tool call; otherwise (e.g., collapsed into a tool streak, scrolled out of the live window into older history, or a legacy pre-upgrade check-in card), it renders at the bottom of the transcript before pending local prompts. Every open card renders exactly once, shares draft/selection/submission state with Priority via `useUiStore.decisionDrafts`, transitions cleanly to the expanded `You · Decision` transcript receipt once answered, and shows a distinctly colored sticky jump pill when all open cards are scrolled off-screen.
2. **In the Go TUI (`go/internal/tui`, `go/internal/cli`, `go/internal/l10n`):** While viewing a session that has one or more open Decision Cards (and no blocking ACP elicitation/permission dialog), a distinctly colored, high-visibility 1–2 row Decision Card strip sits directly above the composer. The operator can immediately spot the waiting decision, toggle options (`Alt+1..9` or click), confirm via the highlighted `[Confirm]` button, page across multiple open cards (`Alt+[` / `Alt+]` or `◀`/`▶`), or expand (`Alt+e` or click) into an in-place scrollable Decision Card dock above the composer with full evidence/tables, Context Q&A (`Alt+q 1..9`), Quick Reply, Confirm, Resume, and Dismiss — all sharing one single state owner (`d.notifications.decisions`) with Priority and never colliding with readline composer chords (`Alt+d`, `Alt+b`, `Alt+f`, `Alt+Enter`, `Enter`) or shrinking terminals into "Terminal too small".

## Progress

- [x] (2026-12-10 17:15Z) Completed read-only architecture audit of `go/internal/client/transcript.go`, `go/internal/core/mjolnir_mcp.go`, `go/internal/tui/{combined,decision_cards,priority_cards,actions,surface_controls,dashboard_input}.go`, `go/internal/cli/dashboard.go`, `go/internal/chat/{theme,chat_keys,text_input}.go`, and `web/src/features/{conversation,notifications}/*`.
- [x] (2026-12-10 19:18Z) Authored ExecPlan `.agents/plans/inline-session-decision-cards.md`, updated for upstream Web l10n (`web/src/l10n` + `web/scripts/l10ncheck.mjs`) and `useUiStore` resume route typing.
- [x] (2026-12-10 19:41Z) Slice C1 (Web + `go/internal/core` + `go/internal/client`): emitted `decision_id` on `propose_decision` `BrowserTranscriptEntry`, rendered embedded live `<DecisionCardItem />` inside `TranscriptFeed.tsx` with single-array reconciliation + focus preservation on late anchor arrival, bottom fallback, and off-screen jump pill, localized Web strings in `web/src/l10n/catalogs/*.json`, added Go + Vitest tests, rebuilt `go/internal/server/data/web/dist`.
- [ ] Slice C2 (Go TUI + `go/internal/chat` + `go/internal/cli` + `go/internal/l10n`): split into a separate follow-up commit per user check-in decision (`ship_web_first` on `dec_861f174f6d6a289058f401bb7c5e0cb5`), simplifying the collapsed strip and dock confirmation visibility before re-review.
- [x] (2026-12-10 20:44Z) Validated Slice C1 (`gofmt`, Go `l10ncheck`, Web `npm run l10n`, `sumcheck`, `golangci-lint` 0 issues, Web `typecheck` + 33 files / 341 tests + `npm run build`, Go `client`/`server -skip TestSettings`, `./go/scripts/go-dev build ./...`).
- [ ] Pass `request_review` on Slice C1, merge upstream, push to `origin/master`, and install all 7 optimized binaries into `/home/jonathan/.local/bin/`.

## Surprises & Discoveries

- Observation: `Alt+d` is bound to Emacs/readline forward word deletion in both `go/internal/chat/chat_keys.go:380` and `go/internal/chat/text_input.go:292`, while `Alt+Enter` inserts a newline in the composer (`chat_keys.go:386`).
  Evidence: Ripgrep of `ModAlt` across `go/internal/chat`, `go/internal/tui`, `go/internal/cli`.
  Impact: The in-session expand/collapse shortcut must NOT be `Alt+d`; use `Alt+e` instead, which is unused across composer, `text_input`, and `actions.go`. Keep `Enter` owned by the composer while collapsed; use `Alt+1..9` to toggle options and `Alt+[` / `Alt+]` to cycle cards on the session, and route `Enter` / `Ctrl+Enter` / typing to the card only while the expanded inline dock holds focus (`Esc` or `Alt+e` returns focus to the composer).
- Observation: `go/internal/core/mjolnir_mcp.go:218` already provides `core.ParseMjolnirMCPToolTitle(title)` covering every harness naming convention (`mcp__mj-agents__propose_decision`, `mj-agents_propose_decision`, `Run mcp_mj-agents_propose_decision`, `mcp  mj-agents  propose decision`, etc.).
  Evidence: `go/internal/transcript/transcript.go:939-942` and `go/internal/transcript/transcript_test.go:606-616`.
  Impact: Reuse `core.ParseMjolnirMCPToolTitle` in `go/internal/client/transcript.go` rather than inventing a new tool-name matcher; strictly require `tool.Tool == "propose_decision"` so `append_decision_context` and `withdraw_decision` never double-anchor a card.
- Observation: `web/src/features/conversation/TranscriptFeed.tsx` strictly forbids `scrollIntoView` and inline positioning — `useConversationScroll.ts` owns all scroll corrections under `overflow-anchor: none`.
  Evidence: File header comment at `TranscriptFeed.tsx:18-23` and `useConversationScroll.ts:4-16`.
  Impact: Add a `scrollToElement(target: HTMLElement)` method to `ConversationScroll` that calls `releaseFollow()` and adjusts `scroller.scrollTop` via `getBoundingClientRect()`, rather than calling `scrollIntoView`.
- Observation: Upstream landed `web/src/l10n` (`t`, `tc`, `tf`, `tn`, `tfc`) and `web/scripts/l10ncheck.mjs` (`npm --prefix web run l10n` / `--update`), and `useUiStore`'s `resume` route accepts `from?: 'priority'` only.
  Evidence: `web/scripts/l10ncheck.mjs`, `web/src/l10n/index.ts`, `web/src/stores/useUiStore.ts:30-35`, `web/src/features/notifications/DecisionCardItem.tsx:54`.
  Impact: Wrap all new Web UI text with `web/src/l10n` (`tn`/`t`/`tf`), update `web/src/l10n/catalogs/{source,es,fr,pt-BR}.json`, verify `npm --prefix web run l10n`, and omit `from` on `Resume` navigation when `DecisionCardItem` renders in `embedded` mode.

## Decision Log

- Decision: Keep a single state owner (`d.notifications.decisions` in TUI; `useUiStore.decisionDrafts` + `useSessionStore.decisionCards` in Web) across Priority and Conversation.
  Rationale: Prevents divergent selection/draft/in-flight submission states when an operator interacts with a card in one view and switches to the other, eliminating double-submission races by construction.
  Date/Author: 2026-12-10 / coordinator
- Decision: Do not add a new `Focus` enum variant in `go/internal/tui` for the expanded inline dock; track `inlineExpanded` and `inlineFocused` inside `decisionPaneState` and route via `HandleInlineDecisionEvent` right beside `HandleNotificationFormEvent` in `go/internal/cli/dashboard.go`.
  Rationale: Avoids changing the Tab focus ring and exhaustive `Focus` switches across 15+ files/tests while giving the expanded dock clean, deterministic keyboard ownership that yields automatically on session switch, view switch, modal open, or blocking ACP elicitation.
  Date/Author: 2026-12-10 / coordinator
- Decision: Carve TUI inline strip/dock height out of `band.transcript` AFTER `allocateCombinedHeights` succeeds rather than raising layout minimums.
  Rationale: Preserves existing minimum terminal dimensions across all stacked and side-by-side layouts so an open decision card can never replace the dashboard with `"Terminal too small"`.
  Date/Author: 2026-12-10 / coordinator
- Decision: Show ALL open Decision Cards for the currently open session in both TUI and Web Conversation views, even if `session.NotificationsIgnored` is true.
  Rationale: Muting suppresses Priority/alert noise; when the user explicitly opens the session's conversation, hiding an open decision card would leave them unable to see or answer it in context.
  Date/Author: 2026-12-10 / coordinator
- Decision: Use `Alt+e` for TUI inline expand/collapse (with `Esc` collapsing when expanded+focused), `Alt+1..9` for option selection, and `Alt+[` / `Alt+]` for paging multiple cards on the session.
  Rationale: Preserves readline `Alt+d` (kill word forward), `Alt+b`/`Alt+f`, `Alt+Enter`, and composer `Enter` with zero conflicts.
  Date/Author: 2026-12-10 / coordinator

## Outcomes & Retrospective

To be filled upon completion.

## Context and Orientation

Key files and existing contracts:

- **Go transcript projection (`go/internal/client/transcript.go`):**
  - `MaterializedChatEntryWithOutputs` converts a `core.TranscriptItem` (`core.TranscriptBodyTool`) into `core.ChatEntry`, decoding `acp.ToolCall` (`call.Title`, `call.RawOutput`, `call.Content`) and calling `transcript.ToolContentDetails(...)`.
  - `BrowserTranscriptEntry` and `BrowserEntry` serialize each entry for the Web viewer.
  - `BrowserProjectionEntries` projects entries after Rich-mode collapse; collapsed tool streaks merge consecutive tool calls into a synthetic summary row.
- **Web Conversation & Decision Cards (`web/src/`):**
  - `web/src/api/types.ts`: defines `BrowserTranscriptEntry` and `DecisionCard`.
  - `web/src/stores/useSessionStore.ts`: holds live `decisionCards: DecisionCard[]` updated via snapshot and runtime stream deltas (`decision_cards_reset` / `decision_cards_batch` / `decision_cards_synced` / `decision_card_upserted` / `decision_card_removed`).
  - `web/src/stores/useUiStore.ts`: holds `decisionDrafts[decisionId]` (`selected`, `draft`, `pending`, `error`) shared by every mounted `DecisionCardItem`.
  - `web/src/features/notifications/DecisionCardItem.tsx`: self-contained localized Decision Card component supporting options, confirmation, Context Q&A disclosures, Quick Reply, Dismiss, Resume (when suspended), and `⌘1..9`/`Ctrl+1..9` when focused.
  - `web/src/features/conversation/ConversationView.tsx`: mounts `ConversationHeader`, `TranscriptFeed`, `LiveActivityBars`, `ElicitationHost`, and `Composer`.
  - `web/src/features/conversation/TranscriptFeed.tsx`: renders earlier history, `entries`, `pending` prompts, and `scroll.showJumpPill`.
  - `web/src/features/conversation/useConversationScroll.ts`: end-follow scroll engine (`scrollerRef`, `contentRef`, `streamingRef`, `releaseFollow`, `follow`, `onScroll`).
  - `web/src/l10n/index.ts` and `web/src/l10n/catalogs/{source,es,fr,pt-BR}.json`: localization helpers and catalogs verified by `npm --prefix web run l10n`.
  - Built web assets are embedded by Go at `go/internal/server/data/web/dist` (built via `npm run build` in `web/`).
- **Go TUI & CLI event loop (`go/internal/tui/`, `go/internal/cli/`, `go/internal/chat/`, `go/internal/l10n/`):**
  - `go/internal/tui/decision_cards.go`: owns `decisionPaneState` (`d.notifications.decisions`), `SurfaceControlDecision`, `SetDecisionCards`, `decisionCard`, `decisionReplyMut`, `handleDecisionKey`, `toggleDecisionOption`, `toggleDecisionContext`, `selectedDecisionOption`, `submitDecision`, `activateDecisionControl`, `DecisionResponseFinished`, `decisionBody` (cached), and `decisionStatusText`.
  - `go/internal/tui/combined.go`: `RenderCombinedWithChatAccess` computes `conversationArea`, splits `pane.Rect` into `band.transcript` and `band.prompt`, and calls `active.DrawIn(...)` when `!viewingPriority`.
  - `go/internal/tui/surface_controls.go`: `d.surfaceForm` hit-tests every registered `SurfaceControl` (including `SurfaceControlDecision`) ahead of chat mouse routing (`d.ComponentHandlesMouse(mouse)`).
  - `go/internal/cli/dashboard.go`: `dispatchEvent` routes events in order: conversation pointer capture -> `HandleNotificationFormEvent` -> `dashboardPointer` (`ComponentHandlesMouse`) -> `toChat` / `transcriptKey` -> `dashboardResult`.
  - `go/internal/chat/theme.go`: semantic palette (`Warning`, `Accent`, `SurfaceRaised`, `Background`, `Text`, `Muted`, `Error`, `ReverseVideo`).
  - `go/internal/l10n/catalogs/{source,es,fr,pt-BR}.json`: localization catalogs verified by `go -C go/scripts/l10ncheck run . ../..`.

## Plan of Work

Split implementation into two disjoint slices with explicit build/test sequencing (never run `go test` while `npm run build` is modifying `go/internal/server/data/web/dist`):

### Slice C1: Web Live In-Transcript Decision Cards + Go `BrowserTranscriptEntry.DecisionID`

1. **`go/internal/core/transcript.go` and `go/internal/client/transcript.go`:**
   - Add `DecisionID *string` (`json:"-"` runtime field on `core.ChatEntry`) and `DecisionID *string` (`json:"decision_id,omitempty"`) on `client.BrowserTranscriptEntry`.
   - In `MaterializedChatEntryWithOutputs` (`case core.TranscriptBodyTool`): when `call != nil` and `status == core.ToolStatusCompleted`, check `tool, _, ok := core.ParseMjolnirMCPToolTitle(call.Title)`. If `ok && tool.Tool == "propose_decision"`, extract the non-empty `decision_id` string from `call.RawOutput` (handling direct JSON object `{"decision_id":"..."}`, JSON string encoding such an object, or MCP content envelope `{"content":[{"type":"text","text":"..."}]}` / `{"output":"..."}`) or, as fallback, from `entry.ToolContent` text blocks containing JSON with `"decision_id"`. Do NOT match `append_decision_context` or `withdraw_decision`. Set `entry.DecisionID = &id`.
   - In `BrowserEntry(entry)`: copy `cloneString(entry.DecisionID)` onto `BrowserTranscriptEntry.DecisionID`.
   - Add focused tests in `go/internal/client/transcript_test.go` covering:
     - Completed `propose_decision` tool call across harness title formats (`mcp__mj-agents__propose_decision`, `Run mcp_mj-agents_propose_decision`, `mcp  mj-agents  propose decision`) with both direct `RawOutput` JSON and MCP text-block `Content` JSON emits `DecisionID`.
     - Pending or failed `propose_decision` emits no `DecisionID`.
     - Completed `append_decision_context` and `withdraw_decision` calls with `decision_id` in output emit NO `DecisionID`.

2. **`web/src/api/types.ts`:**
   - Add optional `decision_id?: string;` to `BrowserTranscriptEntry`.

3. **`web/src/features/notifications/DecisionCardItem.tsx`:**
   - Extend props with optional `embedded?: boolean` and `onBeforeExpand?: () => void`.
   - When `embedded` is true:
     - Render with high-visibility in-transcript framing (`border-warn/60 bg-warn/5 border-l-4 border-l-warn` for review check-ins or `border-accent/60 bg-accent/5 border-l-4 border-l-accent` for ordinary decisions, preserving dark/light readability via existing theme tokens).
     - Omit redundant workspace/session title metadata and omit the `Open Session ↗` button (keep `Decision` / `Review check-in` badge, relative age, suspended/working status, `Resume` when suspended, headline, recommendation, summary, evidence, options, Confirm, Context Q&A, Quick Reply, error, and Dismiss for non-check-ins).
     - When clicking `Resume` in embedded mode, omit `from` (`navigate({ name: 'resume', workspaceId: row.workspace_id, sessionId: row.id })`) rather than passing `from: 'priority'`.
     - Before expanding a Context Q&A item (`!expanded.includes(qaKey)`), invoke `onBeforeExpand?.()` so `useConversationScroll` detaches cleanly before card growth.
   - Keep default (`embedded` falsy) rendering in `NotificationsView` unchanged.

4. **`web/src/features/conversation/useConversationScroll.ts`:**
   - Add `scrollToElement: (target: HTMLElement) => void` to `ConversationScroll`:
     - Calls `releaseFollow()`.
     - Reads `scroller = scrollerRef.current`; computes `delta = target.getBoundingClientRect().top - scroller.getBoundingClientRect().top - 16`; updates `scroller.scrollTop = Math.max(0, scroller.scrollTop + delta)` and syncs `previousTop`/`previousHeight` via `onScroll()`.
   - Add unit test in `web/src/features/conversation/__tests__/useConversationScroll.test.ts` (or existing scroll test file) proving `scrollToElement` releases end-follow and scrolls cleanly without `scrollIntoView`.

5. **`web/src/features/conversation/ConversationView.tsx` and `TranscriptFeed.tsx`:**
   - In `ConversationView.tsx`:
     - Select `decisionCards` from `useSessionStore(state => state.decisionCards)` and derive `openDecisionCards` filtered to `card.session_id === sessionId && card.status === 'open'`, sorted chronologically (`created_at_ms` ascending, `decision_id` tie-break) so multiple cards read naturally in transcript order.
     - Include `openDecisionCards.map(c => c.decision_id + ':' + c.updated_at_ms).join(',')` in `contentVersion` passed to `useConversationScroll` so arriving cards trigger end-follow when the user is at the bottom.
     - Pass `session` (`detail`) and `openDecisionCards` into `TranscriptFeed`.
   - In `TranscriptFeed.tsx`:
     - Build a `Map<string, DecisionCard>` of `openDecisionCards`.
     - Maintain a `firstAnchorKeyByCardId = new Map<string, string>()` scanning `entries` in order: the first rendered `BrowserTranscriptEntry` whose `entry.decision_id` matches an open card claims that card. Every remaining open card goes into `unanchoredCards` rendered at the bottom of `transcript-rows` (right before `pending` prompts). This guarantees exact-once rendering with zero duplicates even on idempotent retries, and guarantees collapsed/out-of-window/legacy cards still appear live in the transcript.
     - Render each embedded card inside a wrapper `<div ref={...} data-testid="inline-decision-card" data-decision-id={card.decision_id}>` directly after its anchored `TranscriptRow` (or in the bottom fallback block).
     - Suppress `<EmptyFeed />` when `openDecisionCards.length > 0`.
     - Run a 30-second interval clock only while `openDecisionCards.length > 0` so `relativeTime` stays fresh without background churn when no cards are open.
     - Observe all mounted inline card wrappers via a single `IntersectionObserver` scoped to `scroll.scrollerRef.current` (if `IntersectionObserver` is defined in the environment). Track the set of currently intersecting card IDs. When `openDecisionCards.length > 0` and zero open cards intersect the viewport, display a distinctly colored sticky pill (`data-testid="jump-to-decision"`), localized via `tn(openDecisionCards.length, 'Decision waiting · Jump', '%d decisions waiting · Jump', openDecisionCards.length)`. Clicking it calls `scroll.scrollToElement(el)` on the first open card's element and focuses the card article (`preventScroll: true`).
     - Render both the Decision jump pill (when visible) and `scroll.showJumpPill` (`Jump to bottom`) inside the same bottom-centered flex wrapper with `gap-2` so they never overlap.
   - Update Web l10n catalogs via `npm --prefix web run l10n -- --update`, translate all new messages in `web/src/l10n/catalogs/{es,fr,pt-BR}.json` following `.agents/docs/translation-glossary.md`, and verify `npm --prefix web run l10n` exits 0.
   - Add thorough Vitest tests in `web/src/features/conversation/__tests__/inlineDecisionCards.test.tsx` covering:
     - Anchoring directly after matching `propose_decision` tool row.
     - Bottom fallback for unanchored cards (review check-ins, collapsed/out-of-window cards) and exact-once deduplication when two rows share `decision_id`.
     - Shared draft/selection/pending state between embedded card and `useUiStore.decisionDrafts` (selecting option, confirming dispatches `respond-decision`, card disappears when stream drops it, and Slice A `You · Decision` receipt renders).
     - Off-screen sticky jump pill appears when cards are out of view, hides when any card is intersecting, and jumps via `scroll.scrollToElement` without calling `scrollIntoView`.
     - Muted session still shows its open card in its own Conversation view; suspended card shows Resume button navigating without `from: 'priority'`.

### Slice C2: Go TUI Colored In-Session Deck Strip + Expandable Inline Dock

1. **Inline state & helpers (`go/internal/tui/decision_cards.go`):**
   - Extend `decisionControlKind` with:
     - `decisionControlInlineToggle` (expand/collapse the inline dock)
     - `decisionControlInlinePrev` / `decisionControlInlineNext` (cycle open cards on the session)
     - `decisionControlInlineFocusReply` (click inside the expanded dock's Quick Reply input)
     - `decisionControlInlineSend` (click `[Send]` inside the expanded dock)
     - `decisionControlInlineDismiss` (click `[Dismiss]` inside the expanded dock)
   - Add `Inline bool` to `SurfaceControlDecision`.
   - Extend `decisionPaneState` with minimal inline state:
     - `inlineSession string`
     - `inlineCardID string`
     - `inlineExpanded bool`
     - `inlineFocused bool`
     - `inlineScroll int`
     - `inlineMaxScroll int`
     - `inlineArea *uv.Rectangle`
     - `inlineReplyArea *uv.Rectangle`
   - Add `(d *DashboardState) sessionDecisionCards(sessionID string) []*core.DecisionCard`: returns open cards in `*d.decisionCards.Get()` matching `sessionID`, ordered newest `CreatedAtMs` first then `DecisionID` ascending (matching Priority's `Decisions` tab order).
   - Add `(d *DashboardState) activeInlineDecision(sessionID string) (*core.DecisionCard, int, int)`: reconciles `inlineSession` (resetting `inlineExpanded`/`inlineFocused`/`inlineScroll`/`inlineCardID` on session change), picks `inlineCardID` if still present else index `0`, and returns `(card, index, total)`.
   - In `SetDecisionCards`: prune `inlineCardID` if removed; if the active session now has zero open cards, clear `inlineExpanded`, `inlineFocused`, `inlineScroll`, `inlineCardID`.
   - In `activateDecisionControl(control SurfaceControlDecision)`:
     - When `control.Inline` is true: verify `!d.ViewingPriority()`, verify `sessionID, ok := d.CurrentSessionID()` and `card := d.decisionCard(control.DecisionID)` exists with `card.SessionID == sessionID`. Do NOT call `focusPriorityCard` or set `d.focus = FocusNotifications`. Handle every control kind cleanly:
       - `decisionControlOption`: `d.toggleDecisionOption(card, control.Index)` (keep `inlineFocused` as-is).
       - `decisionControlQA`: `d.toggleDecisionContext(card, control.Index)`.
       - `decisionControlConfirm`: submit selected option + trimmed `decisionReplyMut` note via `d.submitDecision(...)` (keep focus safe; if card was expanded, stay expanded showing `"Sending your answer…"` until stream clears it!).
       - `decisionControlResume`: `return d.BeginResumeFor(card.SessionID)`.
       - `decisionControlInlineToggle`: toggle `inlineExpanded`; when expanding set `inlineFocused = true` and `inlineScroll = 0`; when collapsing set `inlineFocused = false` and `d.FocusPrompt()`.
       - `decisionControlInlinePrev` / `decisionControlInlineNext`: step `inlineCardID` across `sessionDecisionCards(sessionID)` wrapping cleanly, reset `inlineScroll = 0`, clear `qaArmed`.
       - `decisionControlInlineFocusReply`: set `inlineExpanded = true`, `inlineFocused = true`.
       - `decisionControlInlineSend`: if note non-empty and not blocked, `d.submitDecision(card, core.DecisionResponseKindNote, "", note)`.
       - `decisionControlInlineDismiss`: if `!card.IsReviewCheckin()` and not blocked, `d.submitDecision(card, core.DecisionResponseKindDismiss, "", "")`.
     - When `control.Inline` is false: preserve existing Priority behavior verbatim.
   - Add `(d *DashboardState) InlineDecisionOwnsKeyboard(chats map[string]*chat.ActiveChat) bool` and `(d *DashboardState) HandleInlineDecisionEvent(chats map[string]*chat.ActiveChat, event tea.Msg) (DashboardAction, bool)`:
     - First check eligibility: `!d.ModalOpen() && !d.ViewingPriority() && (d.PromptHasFocus() || d.TranscriptHasFocus())`, current session has an open card (`card, _, total := d.activeInlineDecision(sessionID)`), and the visible chat does NOT have an active ACP elicitation (`active == nil || !active.HasElicitation()`). If ineligible, clear `inlineFocused = false` and return `(nil, false)`.
     - Mouse wheel inside `inlineArea` when `inlineExpanded`: scroll `inlineScroll` clamped to `[0, inlineMaxScroll]` and return `(DashboardActionNone{}, true)` (so wheel over the dock scrolls the dock, never the transcript).
     - Click outside `inlineArea` (e.g. clicking the composer or transcript): clear `inlineFocused = false` and return `(nil, false)` so the click still lands on the composer/transcript!
     - Paste (`tea.PasteMsg`) when `inlineFocused`: normalize CRLF/CR to space/newline and paste into `decisionReplyMut(card.DecisionID, card.SessionID).editor`, returning `(DashboardActionNone{}, true)`.
     - Key presses (`tea.KeyPressMsg`):
       - If `inlineFocused` is true (expanded dock owns keyboard):
         - `Esc` or `Alt+e`: collapse (`inlineExpanded = false`, `inlineFocused = false`, `qaArmed = false`), `d.FocusPrompt()`, return `(DashboardActionNone{}, true)`.
         - `Tab` / `Shift+Tab`: blur (`inlineFocused = false`, `qaArmed = false`) and return `(nil, false)` so normal focus cycling works without trapping the user!
         - `Alt+[` / `Alt+]`: cycle prev/next card when `total > 1`, consume.
         - `Alt+Up` / `Alt+Down` / `PgUp` / `PgDn`: scroll `inlineScroll` (1 row or page), consume.
         - `d.handleDecisionKey(key, card)`: handles `Alt+1..9` and `Alt+q` + digit, consume.
         - `Ctrl+Enter`: send Quick Reply note if non-empty, return `submitDecision` action.
         - `Enter`: if option selected -> confirm option with optional trimmed note; else if Quick Reply non-empty -> send note; else consume cleanly.
         - `Alt+Enter`: restore retained unsent reply if recoverable, consume.
         - Any other key: respect global chord prefixes (verify `RouteBoundKey` ordering in `cli/dashboard_run.go`); otherwise forward to `decisionReplyMut(card.DecisionID, card.SessionID).editor.HandleKey(key)` and consume!
       - If `inlineFocused` is false (collapsed strip, or expanded but composer clicked):
         - `Alt+e`: toggle `inlineExpanded`; if expanding, set `inlineFocused = true` and `inlineScroll = 0`; if collapsing, set `inlineFocused = false`; consume!
         - `Alt+1..9`: if `!card.Suspended && !d.decisionBlocked(card)` and digit `<= len(card.Options)`, `d.toggleDecisionOption(card, digit-1)` and consume!
         - `Alt+[` / `Alt+]`: when `total > 1`, cycle prev/next card and consume!
         - Every other key (including `Enter`, `Esc`, `Alt+d`, `Alt+b`, `Alt+f`, `Alt+Enter`, plain text) returns `(nil, false)` so the composer and transcript work identically to before!

2. **Colored TUI renderer (`go/internal/tui/inline_decision.go` + `go/internal/tui/combined.go`):**
   - Create `go/internal/tui/inline_decision.go` keeping all strip + dock rendering cohesive and easy to read.
   - In `go/internal/tui/combined.go`:
     - Clear `d.notifications.decisions.inlineArea = nil` and `d.notifications.decisions.inlineReplyArea = nil` at the start of every frame.
     - In the `!viewingPriority` conversation branch (for live chat, standby prompt, or non-failed transition; NOT native-agent or stopped-subagent; and yielding whenever `active != nil && active.HasElicitation()`):
       - Compute the inline region height using `inlineDecisionHeight(dashboard, selectedSessionID, transcriptArea.Dy(), transcriptArea.Dx())`:
         - Reserves at least `minTranscriptRows = 3` rows for the transcript above.
         - Collapsed: wants 2 rows (falls back to 1 row if only 1 spare row, 0 if none).
         - Expanded: wants `min(desiredDockHeight, max(transcriptArea.Dy()-minTranscriptRows, 0), max(transcriptArea.Dy()*60/100, 6))`; if `< 5`, falls back to collapsed strip height (and clears `inlineFocused = false`).
       - Split `transcriptArea` vertically into `upperTranscript` and `inlineRect`; pass `upperTranscript` to `active.DrawIn(...)` (and store `upperTranscript` in `conversationPaneAreas` so `ChatRegionContains` never claims `inlineRect`!), then draw the strip or expanded dock into `inlineRect` and record `inlineArea = &inlineRect`.
   - Visual styling (`go/internal/tui/inline_decision.go`):
     - High-visibility accent palette from `chat.ThemePalette()`:
       - Strip surface: painted background `palette.SurfaceRaised` when `!palette.ReverseVideo`; left rail `┃` in bold `palette.Warning`.
       - Badge (`" DECISION "` or `" REVIEW ROUND %d "`): bold `palette.Background` on `palette.Warning` (or `ModifierReverse | ModifierBold` when `palette.ReverseVideo`).
       - Option chips on collapsed row 2: `[1. Label]` in `chat.Actionable()` (selected chip in `chat.ActiveControl()` bold + `[Confirm]` button in high-contrast bold `palette.Background` on `palette.Accent` / `ModifierReverse` when `palette.ReverseVideo`).
       - Expanded dock: colored top rule/header in `palette.Warning` + `┃` left rail, scrollable `decisionBody` rows (registering controls with `Inline: true`), scroll indicators when overflowing, `decisionStatusText`, shared Quick Reply editor (`DrawSingleLinePrompt`), and `[Confirm option N]`, `[Resume]`, `[Dismiss]` (non-check-ins), `[Collapse Esc]` buttons.
   - Check `go/internal/cli/dashboard.go`, `go/internal/cli/dashboard_run.go`, and `go/internal/cli/dashboard_surface.go`:
     - In `dispatchEvent`: invoke `HandleInlineDecisionEvent` right after `HandleNotificationFormEvent` (and before `dashboardPointer` / `toChat` routing; mouse clicks on `SurfaceControlDecision` still go cleanly through `ComponentHandlesMouse` -> `dashboardResult` -> `activateSurfaceControl`).
     - In `dashboard_run.go`: pass `c.dashboard.NotificationFormOwnsKeyboard() || c.dashboard.InlineDecisionOwnsKeyboard(c.chats)` to `openingCancelEvent` so pressing `Esc` to close the expanded inline dock during an attach does not accidentally cancel the attach.
     - In `go/internal/cli/dashboard_surface.go`: ensure `PasteTarget` / `HandlePaste` handles `InlineDecisionOwnsKeyboard` if clipboard paste is triggered via `Ctrl+Alt+V`.

3. **Localization (`go/internal/l10n`):**
   - Wrap all new human-facing TUI strings in `l10n.T` / `l10n.F` (reusing existing catalog strings wherever identical).
   - Run `env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache go -C go/scripts/l10ncheck run . -update ../..`.
   - Translate every new key in `go/internal/l10n/catalogs/{es,fr,pt-BR}.json` following `.agents/docs/translation-glossary.md`, then verify `l10ncheck` exits 0 cleanly.

4. **TUI Tests (`go/internal/tui/inline_decision_test.go`):**
   - Strip renders with unmistakable warning color / badge / headline / option chips above composer when session has an open card; does NOT render when session has no open card or when Priority is open.
   - Layout minimums: at minimum stacked and side-by-side heights, an open card NEVER produces `"Terminal too small"` (gracefully shrinks to 1 row or omits).
   - Yields to blocking ACP elicitation form on the active chat.
   - `Alt+1..9` selects option on strip without submitting; clicking `[Confirm]` dispatches `DashboardActionRespondDecision` and shares `inFlight`/`selected` state with Priority.
   - `Alt+d` and `Enter` in collapsed state still pass through to the composer (never hijacked).
   - `Alt+e` expands into scrollable inline dock, focuses Quick Reply, supports `Alt+q 1..9` Q&A, wheel scroll, `Enter` confirm / Quick Reply send, `Dismiss` (hidden on review check-ins), `Alt+[` / `Alt+]` multi-card paging, and `Esc` collapses back to composer.
   - Switching sessions or closing/resolving the last card resets expansion and focus cleanly.
   - Muted session still displays its open card in-session; suspended card renders Resume button and disables options.

## Concrete Steps

All commands run from `/home/jonathan/Projects/mjolnir/.mj/clones/2b8b86079aba42b9f672c7629c9f364c`.

1. Implement Slice C1 (`go/internal/core/transcript.go`, `go/internal/client/transcript.go`, `go/internal/client/transcript_test.go`, `web/src/**`), then run:
   - `npm --prefix web run l10n`
   - `cd web && npm run typecheck && npm test && npm run build`
   - `env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache ./go/scripts/go-dev test -count=1 ./internal/client/...`
2. Implement Slice C2 (`go/internal/tui/{decision_cards,inline_decision,combined,dashboard_input}.go`, `go/internal/cli/{dashboard,dashboard_run,dashboard_surface}.go`, `go/internal/tui/inline_decision_test.go`, `go/internal/l10n/catalogs/*.json`), then run:
   - `env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache go -C go/scripts/l10ncheck run . -update ../..` (translate new keys, then verify without `-update`)
   - `env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache TZ=UTC ./go/scripts/go-dev test -count=1 ./internal/tui/... ./internal/chat/...`
3. Run integrated full validation (after `npm run build` has finished):
   - `gofmt -l <changed Go files>`
   - `npm --prefix web run l10n`
   - `env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache go -C go/scripts/l10ncheck run . ../..`
   - `(cd go/scripts/fmacheck && env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache go run . ../..)`
   - `(cd go && env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache go vet -vettool=/home/jonathan/.cache/mjolnir/build/mj-sumcheck ./internal/core/... ./internal/client/... ./internal/chat/... ./internal/tui/... ./internal/cli/... ./internal/server/...)`
   - `(cd go && env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache GOLANGCI_LINT_CACHE=/home/jonathan/.cache/mjolnir/build/golangci-lint-cache /home/jonathan/.local/share/mise/installs/aqua-golangci-golangci-lint/2.16.0/golangci-lint-2.16.0-linux-amd64/golangci-lint run --allow-parallel-runners ./internal/core/... ./internal/client/... ./internal/chat/... ./internal/tui/... ./internal/cli/... ./internal/server/...)`
   - `env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache ./go/scripts/go-dev build ./...`
   - `env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache MJ_DATA_DIR=/home/jonathan/.cache/mjolnir/build/cli-data-test ./go/scripts/go-dev test -count=1 ./internal/cli/...`
   - `env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache ./go/scripts/go-dev test -count=1 -skip TestSettings ./internal/server/...`
   - `env -u BASH_ENV -u GOFLAGS GOCACHE=/home/jonathan/.cache/mjolnir/build/go-cache ./go/scripts/build.sh`

## Validation and Acceptance

Acceptance is met when:
- All existing golden tests in `go/internal/tui` (run under `TZ=UTC`) continue to pass without unintended diffs (no open cards in baseline goldens, so baseline frames are unchanged).
- New unit/render tests prove both TUI strip/dock and Web live embedded card + jump pill behavior across all edge cases (single card, multi-card paging, review check-in, muted session, suspended session, ACP elicitation yielding, tight terminal heights, readline chord preservation, shared Priority/Conversation draft & submission state, and clean receipt transition).
- `gofmt`, Go `l10ncheck`, Web `npm run l10n`, `fmacheck`, `sumcheck`, `golangci-lint`, full Go compile-check, Web `typecheck`/`test`/`build`, and `./go/scripts/build.sh` all exit 0.
- `request_review` passes clean, upstream is merged and compile-checked, commit is pushed to `origin/master`, and all 7 optimized binaries are installed and verified via `go version -m`.

## Idempotence and Recovery

- All edits are pure source changes + deterministic `web/` bundle rebuild + `l10n` catalog regeneration; no database schema migration is required.
- If `npm run build` fails midway, rerun `cd web && npm run build` to restore `go/internal/server/data/web/dist` before running any Go tests.
- Never run `go test` concurrently with `npm run build` because `go/internal/server` embeds `data/web/dist`.

## Artifacts and Notes

- Worker reconnaissance notes from earlier slices:
  - `.mj/agents/ef30f967712072765b39b4920c573c61/` (initial layout map)
  - `.mj/agents/5af07d8824fa35b5335d19e6327cd956/` (receipts + inline cards map)

## Interfaces and Dependencies

- **Go wire addition (backward-compatible optional JSON field):**
  - `go/internal/client/transcript.go`: `BrowserTranscriptEntry.DecisionID *string` (`json:"decision_id,omitempty"`).
  - `go/internal/core/transcript.go`: `ChatEntry.DecisionID *string` (in-memory projection field, `json:"-"`).
- **Web TypeScript interfaces:**
  - `web/src/api/types.ts`: `BrowserTranscriptEntry.decision_id?: string`.
  - `web/src/features/notifications/DecisionCardItem.tsx`: `embedded?: boolean`, `onBeforeExpand?: () => void`.
  - `web/src/features/conversation/useConversationScroll.ts`: `ConversationScroll.scrollToElement: (target: HTMLElement) => void`.
- **Go TUI exports consumed by `go/internal/cli`:**
  - `(*tui.DashboardState).InlineDecisionOwnsKeyboard(chats map[string]*chat.ActiveChat) bool`
  - `(*tui.DashboardState).HandleInlineDecisionEvent(chats map[string]*chat.ActiveChat, event tea.Msg) (DashboardAction, bool)`
