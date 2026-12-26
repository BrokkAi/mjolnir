# Unified Chronological Tool-Call List Across TUI, Web, and Desktop

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

Today, Mjolnir's grouped transcript mode splits consecutive tool activity into separate blocks: completed tool calls are mashed into a single comma-delimited summary row (`Read a.go, Edit b.go, cat out.txt`), while running or failed tool calls appear in separate rows below it. On the Web and Electron Desktop viewers, grouped tool rows also lose their individual `stable_id`, so clicking a grouped row cannot fetch individual tool details from the server, and collapsed tool cards display the generic status label `"Tool · done"` instead of each call's actual summary.

After this change, every consecutive run of tool calls in grouped mode renders as one unified chronological vertical list across all three front ends (terminal TUI, Web/mobile browser, and Electron Desktop):

- Each tool call appears in arrival order on its own compact line, color-coded consistently: yellow while running or pending, gray when finished, and red when failed.
- Each list displays the most recent 6 tool calls by default so the window rolls upward as new calls arrive, with an interactive expand arrow at the top (`▸ N earlier tool calls` / `▾ Hide earlier`) to reveal or re-hide older calls in that list.
- Every individual tool call — both in the visible 6 and after expanding earlier calls — is individually clickable to expand its full input, output, diffs, and error details in place without splitting the list.
- Tools awaiting human approval remain visibly unhidden outside the collapsed window so they can never be obscured behind earlier items.
- Raw mode (TUI) and Inline-with-output mode (`tool_output = "inline"` on TUI, Web, and Desktop) continue to render individual rows as before.

## Progress

- [x] (2026-12-25 22:00Z) Mapped all Go transcript grouping, TUI rendering/hit-testing/hydration, Web transcript projection/rendering, and Electron Desktop shared component wiring.
- [x] (2026-12-25 22:30Z) Authored ExecPlan covering shared Go client grouping, TUI list rendering and interaction, Web/Desktop shared `ToolCallList` component, localization catalogs, and validation.
- [x] (2026-12-25 22:39Z) Milestone 1: Updated shared Go grouping and browser projection (`go/internal/client/`) so one streak owns all ordinary consecutive tool calls, retains individual `stable_id`s for the browser, and updates `RichPresentationKey` (v3) and `settings_schema.go`.
- [x] (2026-12-25 22:39Z) Milestone 2: Implemented the unified chronological 6-item list, expand arrow, color coding, in-place individual click-for-details, hydration invalidation, copy/link tracking, scrollbar estimation, and updated tests/goldens in TUI (`go/internal/chat/`).
- [x] (2026-12-25 22:34Z) Milestone 3: Implemented the shared Web/Desktop `ToolCallList` and updated `ToolCard` and `TranscriptFeed` in `web/src/features/conversation/`, updated Web unit tests and l10n catalogs, and verified Electron Desktop typecheck and build.
- [x] (2026-12-25 22:43Z) Milestone 4: Rebuilt embedded `go/internal/server/data/web/dist`, passed full Go and Web l10n checks, and validated Go (`client`, `chat`, `tui`, `server`, `transcript`), Web (typecheck, 772 tests, build, dist checks), and Electron Desktop (typecheck, build). Before-push review, push, and local install pending.

## Surprises & Discoveries

- Observation: On Web and Desktop today, `go/internal/client/transcript.go` sets `BrowserTranscriptEntry.Label` to `"Tool · done"` / `"Tool · running"` and puts the actual tool summary in `Lines[0]`, yet `ToolCard.tsx` displayed `entry.label` in grouped mode.
  Evidence: `go/internal/client/testdata/golden/delivered-message-browser-history.txt:46-68` shows `"label": "Tool · running", "lines": ["cargo test"]`, while `web/src/features/conversation/ToolCard.tsx:310-312` returned `entry.label` when `!inlineTools`. Fixing grouped tool rows to display `entry.lines[0] || entry.label` makes actual tool names and file targets visible immediately on Web and Desktop.
- Observation: In TUI, `ChatState.invalidateToolDetailRows(index)` (`go/internal/chat/chat_transcript.go:1188-1193`) only clears `renderCache.entries[index]`. If an expanded tool call remains inside a tool group instead of splitting the group, its entry index is `EntryCollapseHidden` while its rendered rows live in the group head's cached entry.
  Evidence: Without tracking the group head index (`EntryCollapse.Head`), asynchronous tool-detail hydration for a clicked tool inside a group would not repaint the group head.
- Observation: Electron Desktop (`desktop/src/app/Conversation.tsx:248-254` and `desktop/vite.config.ts:18-27`) aliases `@/` to `../web/src` and renders `TranscriptFeed` directly from `web/src/features/conversation/`, sharing CSS tokens via `desktop/src/styles/desktop.css`. Updating `web/src/features/conversation/` updates both Web/mobile and Desktop from one source of truth.
- Observation: Playwright E2E suites (`tests/e2e/web/conversation-scroll.spec.js:226` and `tests/e2e/web/reliability.spec.js:247`) locate individual tool items via `data-testid="tool-card"` and expanded bodies via `data-testid="tool-card-body"`. Keeping those test IDs on each item inside `ToolCallList` preserves E2E compatibility automatically.

## Decision Log

- Decision: Expand clicked tool calls in place inside the unified list rather than splitting the list into two separate lists.
  Rationale: Splitting a 10-call list on clicking call #7 would break `[1..10]` into `[1..6]` + expanded `#7` + `[8..10]`, unexpectedly popping hidden calls #1–#4 onto screen and jumping the viewport. Expanding in place keeps the `▸ N earlier` fold intact and matches Web/Desktop behavior identically.
  Date/Author: 2026-12-25 / Coordinator.
- Decision: Key per-list expansion state (`showAll` on Web, `expandedToolGroups` on TUI) by the first tool call's durable identity (`firstTool.StartSeq` in TUI, `entryKey(items[0])` in Web).
  Rationale: New tools appended to the end of the run and new interleaved thoughts that fold ahead of the run never change the first tool's identity, so a user's open `▾ Hide earlier` state persists smoothly across streaming updates and resets.
  Date/Author: 2026-12-25 / Coordinator.
- Decision: Emit individual `BrowserTranscriptEntry` rows (not a synthetic comma-joined blob) for grouped tool runs from `BrowserProjectionEntries`, and group consecutive non-approval `role === 'tool'` rows on the client in `TranscriptFeed.tsx`.
  Rationale: Every tool call keeps its real `stable_id` for lazy `GET /api/v1/sessions/{id}/items/{stable_id}/detail` lookups; incremental `after_seq` polling sends only the single changed or newly appended tool row instead of resending the entire group on every tick; and client-side expand/collapse requires no server round-trip.
  Date/Author: 2026-12-25 / Coordinator.
- Decision: Keep `AwaitingApproval` tool calls outside collapsed tool streaks on both TUI and Web/Desktop.
  Rationale: A permission prompt waiting for user input must never be folded behind `▸ N earlier`; keeping it ungrouped guarantees immediate visibility and causes it to rejoin the chronological list automatically once resolved.
  Date/Author: 2026-12-25 / Coordinator.
- Decision: Render every non-approval tool run in Rich + Grouped mode (including a 1-tool run) with the same compact single-line-per-tool vertical list format.
  Rationale: Avoids a jarring layout morph when the second tool call arrives right after the first, and keeps visual chrome minimal and consistent from 1 tool through N tools.
  Date/Author: 2026-12-25 / Coordinator.
- Decision: Lift Web/Desktop per-call open state (`expandedTools`) to `TranscriptFeedContent` (keyed by durable `entryKey`, reset per `sessionId`), making `ToolCard` strictly controlled and deleting its dual local/controlled state, and remap TUI scrolled `TranscriptAnchorRow`s when a hidden entry merges into an earlier `EntryCollapseSummary` head.
  Rationale: Keeps open tool details mounted and visible across approval resolution, approval splits, list merges, and grouped↔inline toggles (matching TUI's `ChatState.expandedToolCalls` ownership), and prevents a scrolled TUI viewport from jumping past a group when an approval entry resolves into it. Approved via review check-in decision `dec_7045ba6ccb1d886e44396e7744fd0897`.
  Date/Author: 2026-12-25 / Coordinator (user-approved).
- Decision: Give each TUI tool call its own rendered entry (`EntryCollapseGroupMember`) so the streak head draws only any leading thought, fold toggle, and its own call when visible while every subsequent tool draws under its own entry index (or zero rows when folded); fix Web `oldestLivePosition` to compute the minimum live ID across `orderedIds`.
  Rationale: Deletes the multi-entry anchor-remapping workarounds and eliminates approval split/merge jumps, roll-forward viewport drift while reading an open body, and the single-row Down-scroll loop by design; prevents duplicate history rows when a newer thought is projected before an older tool. Approved via review check-in decision `dec_524f9373481b156a383b8fc4a941ff64`.
  Date/Author: 2026-12-25 / Coordinator (user-approved).

## Outcomes & Retrospective

All three front ends (TUI, Web/mobile browser, and Electron Desktop) now share one chronological tool-call list model with `DefaultVisibleToolGroupSize = 6`:

- Consecutive non-approval tool calls (running/pending, completed, failed, ended-after-interrupt) render in arrival order as a single vertical list instead of separate completed comma-lists and running rows.
- Every surface color-codes running/pending yellow, finished gray, and failed red, keeps `AwaitingApproval` outside collapsed folds, and displays the most recent 6 calls by default with an interactive `▸ N earlier tool call(s)` / `▾ Hide earlier` toggle.
- Every individual tool call is clickable in place to inspect full details — including on Web and Electron Desktop, where grouped rows now retain their `stable_id` for lazy `/api/v1/sessions/{id}/items/{stable_id}/detail` fetching and display each call's parser-derived summary (`entry.lines[0]`) rather than generic `"Tool · done"`.
- Full Go `l10ncheck` also caught a missing `//l10n:ignore` on `MjolnirMCPTool.DisplayName()` (`go/internal/core/mjolnir_mcp.go:295`) from the preceding slice, fixed here.

## Context and Orientation

Mjolnir renders conversation transcripts on three surfaces built from two codebases:

1. **Shared Go transcript projection (`go/internal/client/`)**:
   - `go/internal/client/transcript.go` defines `EntryCollapseStates`, `BrowserProjectionEntries`, `RichPresentationKeyWithDisplay`, `BrowserTranscriptProjector`, `EntryGlyph`, `EntryTone`, and `ToolStateName`.
   - `go/internal/client/entry_list.go` wraps `[]core.ChatEntry` with revision tracking and exposes `Collapse` and streak helpers to the terminal renderer.
   - `go/internal/client/settings_schema.go` holds the localized description for `advanced.tool_output`.

2. **Terminal TUI (`go/internal/chat/`)**:
   - `go/internal/chat/chat.go` defines `ChatState` (including `expandedToolCalls` and `expandedDisclosures`).
   - `go/internal/chat/chat_transcript.go` owns `TranscriptRenderCache`, `CachedEntry`, `TranscriptClickTarget`, `prepareRenderCache`, `drawEntry`, `rebuildTranscriptClickTargets`, `toggleTranscriptAt`, `invalidateToolDetailRows`, `transcriptLinkAt`, and `transcriptRowsFrom`.
   - `go/internal/chat/chat_transcript_render.go` renders individual entries, expanded tool details (`entryLogicalLines` with `expandedTool = true`), and tool status glyphs/styles (`toolRowPresentation`, `toolPresentation`).
   - `go/internal/chat/theme.go` defines `UnicodeGlyphs` and `ASCIIGlyphs` plus semantic palette colors (`Warning` = yellow, `Muted` = gray, `Error` = red, `SessionAttention` = approval).

3. **Web/mobile browser and Electron Desktop (`web/src/features/conversation/` and `desktop/`)**:
   - `web/src/features/conversation/TranscriptFeed.tsx` renders the scrollable list of `BrowserTranscriptEntry` rows from `useTranscriptStore`.
   - `web/src/features/conversation/TranscriptRow.tsx` dispatches each entry role to its row component.
   - `web/src/features/conversation/ToolCard.tsx` renders individual tool cards, inline output previews, and lazy detail fetching via `useToolDetail` and `ToolDetailBody`.
   - `web/vite.config.ts` builds the production bundle into `go/internal/server/data/web/dist`, which `go/internal/server/server_assets.go` embeds into the Go binary.
   - `desktop/src/app/Conversation.tsx` mounts the exact same `TranscriptFeed` via the `@/` alias to `../web/src`.

4. **Localization catalogs**:
   - Go UI strings live in `go/internal/l10n/catalogs/{source,es,fr,pt-BR}.json`, checked by `go run ./scripts/l10ncheck` in `go/`.
   - Web and Desktop UI strings live in `web/src/l10n/catalogs/{source,es,fr,pt-BR}.json`, checked by `npm --prefix web run l10n`.

## Plan of Work

### Milestone 1: Shared Go Grouping and Browser Projection (`go/internal/client/`)

In `go/internal/client/transcript.go`:

- Define `const DefaultVisibleToolGroupSize = 6` as the single Go constant for the default rolling visible window per tool-call list.
- Add `Head int` to `EntryCollapse` (populated when `Kind == EntryCollapseHidden` with the index of the owning `EntryCollapseSummary` head) so TUI cache invalidation, anchoring, copy, and link lookup find a hidden member's rendered group in O(1).
- Update `EntryCollapseStates(entries, mode, tools, expandedToolCalls)`:
  - In `TranscriptRenderModeRich` with `core.ToolOutputGrouped`:
    - A `streakMember` is any `ChatRoleThought` OR any `ChatRoleTool` where `!entry.AwaitingApproval` (covering pending, running, completed, failed, and ended-after-interrupt tools — regardless of whether `expanded(index)` is true, because tools now expand in place inside their list!).
    - A streak becomes `EntryCollapseSummary` whenever it contains at least one tool (`toolCount >= 1`) or more than one thought (`thoughts > 1`). Every member after `start` receives `EntryCollapse{Kind: EntryCollapseHidden, Head: start}`.
    - Non-grouped layouts (`ToolOutputInline`) and standalone non-streak tools (such as `AwaitingApproval` or trimmed non-tool entries) keep the existing `EntryCollapseExpanded` when in `expandedToolCalls`.
  - Raw mode and restart-marker coalescing remain unchanged.
- Replace the comma-delimited synthesis (`CollapsedToolSeparator`, `CollapsedToolEntry`, `collapsedToolEntryRefs`) with chronological streak projection:
  - `CollapsedStreakEntries` / `collapsedStreakEntryRefs` returns the newest `ChatRoleThought` in the streak (if any), followed by every non-`RawOnly` `ChatRoleTool` in the streak in chronological order, each keeping its original `StartSeq`, `StableID`, `ToolStatus`, `ToolSummary`, `ToolDiffstats`, `RecordedAtMs`, `ToolEndedAtMs`, and `ToolDetailTrimmed`.
  - Add `StreakGroupInfo` / `EntryList` helpers so `chat` and `client` share one definition of a streak's newest thought, ordered tool members (with their source indices), and durable group key (`firstTool.StartSeq`).
- Update `RichPresentationKeyWithDisplay`:
  - Bump the digest version tag to `"rich-presentation-v3"` so connected browsers replace any old synthetic comma-row DOM cleanly on upgrade.
  - Inside an `EntryCollapseSummary` streak, hash only the structural topology that requires an append-only browser to drop or reorder rows: hidden/folded thoughts, any thought that moved ahead of an earlier tool, omitted `RawOnly` entries, and the layout mode. Do not hash ordinary tools appended to the end of a streak, so streaming tools #2..#10 update incrementally via `after_seq` without DOM resets while folding a new thought ahead of tools or switching `grouped`/`inline` changes `PresentationKey`.
- Update `go/internal/client/entry_list.go` to expose the streak's newest thought and tool entries cleanly instead of `CollapsedTools` with comma titles.
- Update `go/internal/client/settings_schema.go` description for `tool_output` to explain the unified latest-6 list with an expand arrow.
- Update `go/internal/client/transcript_test.go` (and any client goldens carrying `presentation_key`) to assert chronological individual tool emission (preserving `StableID`), thought-before-tools ordering, `AwaitingApproval` staying ungrouped, and `PresentationKey` stability on tool append vs change on thought fold / layout toggle.

### Milestone 2: Terminal TUI Unified List (`go/internal/chat/`)

In `go/internal/chat/theme.go`:

- Add `DisclosureClosed string` to `Glyphs`: `"▸"` in `UnicodeGlyphs` and `">"` in `ASCIIGlyphs`. (`Dropdown` is already `"▾"` / `"v"`.)

In `go/internal/chat/chat.go` and `go/internal/chat/chat_transcript.go`:

- Add `expandedToolGroups map[uint64]struct{}` to `ChatState` and `TranscriptRenderCache` (keyed by the streak's first tool `StartSeq`). Clear it in `resetToolDetails()`. Include `maps.Equal(cache.expandedToolGroups, expandedToolGroups)` in `prepareRenderCache`.
- Generalize `CachedEntry` hit targets for a tool list:
  - Replace narrow character-span `summaryToolRange` with clean row-range targets (`toolGroupToggleRow int` + `toolGroupKey uint64` for the optional `▸ N earlier` / `▾ Hide earlier` row, and `toolRows []toolRowRange{startRow, endRow, startSeq, entryIndex}` for each visible tool row or in-place expanded tool block).
  - Add `ToolGroupStartSeq uint64` (or `TargetKind`) on `TranscriptClickTarget` so `rebuildTranscriptClickTargets` emits full-width clickable rectangles for the group expand toggle and for every visible tool item (collapsed or expanded).
- Implement unified tool-list rendering in `collapsedStreakLines` (called from `drawEntry` on `EntryCollapseSummary`):
  - If the streak has a newest thought, render it first with `renderTranscriptEntry`.
  - For the streak's chronological tools `tools`:
    - Determine `groupKey = tools[0].StartSeq` and `groupExpanded = expandedToolGroups[groupKey]`.
    - When `len(tools) > client.DefaultVisibleToolGroupSize`:
      - `hidden := len(tools) - client.DefaultVisibleToolGroupSize`.
      - Emit one full-width clickable toggle row at the top of the tool list:
        - Collapsed: `<DisclosureClosed> <l10n.Count(hidden, "%d earlier tool call", "%d earlier tool calls", hidden)>` in `Muted()`, then slice visible tools to `tools[hidden:]` (the most recent 6!).
        - Expanded: `<Dropdown> <l10n.T("Hide earlier")>` in `Muted()`, then render all `tools` chronologically.
    - For each visible tool `tool` (resolving hydrated detail via `cache.detailEntry` when expanded):
      - Determine glyph and color from `toolListItemPresentation(&tool)`:
        - Pending / Running: `ThemeGlyphs().Running` (`●` / `*`), style `Warning` (yellow).
        - Completed: `ThemeGlyphs().Check` (`✓` / `x`), style `Muted` (gray).
        - Failed: trimmed `ThemeGlyphs().Failed` (`×` / `x`), style `Error` (red).
        - Ended after interrupt: `ThemeGlyphs().Stopped` (`■` / `=`), style `Muted` (gray), with muted suffix ` · ended after interrupt`.
      - If `tool.StartSeq` is NOT in `expandedToolCalls`:
        - Render compact 1-line-per-tool row (`<glyph> <summary>`, wrapped cleanly at `width` with 2-cell continuation indent) in the item's status color.
        - If `len(tool.ToolDiffstats) > 0`, render each diffstat compactly indented (`  <diffstat>`, `Muted()`) right under the tool's line.
      - If `tool.StartSeq` IS in `expandedToolCalls`:
        - Render an in-place expanded block right inside the list: a header line (`<Dropdown> <glyph> <summary>` in bold status style + optional timestamp range), followed by the full expanded body from `entryLogicalLines(detailEntry, Rich, &visual, width, true)` indented with the role gutter, plus any `Loading tool details…` or `Tool details unavailable: …` notice from `cache.toolDetail(&tool)`.
      - Record `[startRow, endRow)` in `cached.toolRows` so clicking anywhere on the row (or its expanded body) toggles `expandedToolCalls[tool.StartSeq]`.
    - Append one trailing `emptyRow()`.
- Update `invalidateToolDetailRows(index)` to also clear `s.renderCache.entries[collapse[index].Head]` when `collapse[index].Kind == client.EntryCollapseHidden`.
- Update `toggleTranscriptAt`:
  - If clicking a tool-group toggle target: toggle `s.expandedToolGroups[target.ToolGroupStartSeq]`, reset an anchor inside that group's head entry to `{Entry: headIndex, Row: 0}`, and invalidate selection.
  - If clicking a tool target: toggle `s.expandedToolCalls[target.StartSeq]`, call `s.queueToolDetail(entryIndex, true)` when opening, and if the anchor rests inside that tool or its group head, keep the anchor valid.
- Update `transcriptLinkAt` and `transcriptRowsFrom` so links inside an expanded tool within a tool group remain clickable and selection-copy captures rendered text cleanly.
- Update TUI unit and golden tests (`chat_transcript_test.go`, `chat_transcript_view_test.go`, `chat_transcript_golden_test.go`, and `rich-transcript-tool-presentation{,-macos}.txt`) plus add new tests proving:
  - Mixed running (yellow), completed (gray), and failed (red) tool calls appear in one chronological list.
  - A list of 9 tools defaults to showing `▸ 3 earlier tool calls` + the most recent 6 (#4–#9); appending tool #10 rolls the window to `▸ 4 earlier tool calls` + #5–#10.
  - Clicking `▸ 4 earlier tool calls` expands to `▾ Hide earlier` + all 10 tools; clicking again collapses back to the most recent 6.
  - Clicking any individual tool row (in either the collapsed 6 or expanded full list) expands that tool's detail in place without splitting the list, hydrates trimmed details, and collapses cleanly on second click.
  - `AwaitingApproval` tools stay outside collapsed folds.

### Milestone 3: Shared Web and Electron Desktop Front End (`web/` and `desktop/`)

In `web/src/features/conversation/ToolCard.tsx`:

- Define `export const DEFAULT_VISIBLE_TOOL_GROUP_SIZE = 6;`.
- Update color/status presentation for tool calls across both `ToolCallList` rows and standalone `ToolCard`:
  - `running` (includes pending): yellow pulsing dot (`bg-warn animate-pulse`) and yellow text (`text-warn`).
  - `done`: muted gray dot (`bg-muted/70`) and muted gray text (`text-muted`).
  - `failed`: red dot (`bg-danger`) and red text (`text-danger`).
  - `ended after interrupt`: muted gray dot (`bg-muted/70`) and muted text (`text-muted`) with compact state hint.
  - `waiting for approval`: attention styling (`bg-warn` dot, `text-warn`, highlighted card border `border-warn/50 bg-warn/10`).
- Update tool summary text selection:
  - In grouped mode (`!inlineTools`), display `entry.lines[0] || entry.label` (the parser-derived tool summary such as `Read main.go`, `cat > foo.bar`, `mj_read_remote big.go`) instead of generic `"Tool · done"`.
  - In inline mode (`inlineTools`), keep `entry.tool_title || entry.lines[0] || entry.label` + `<ToolPreview />`.
- Create `ToolCallList` (memoized cleanly with `memo`, keyed in `TranscriptFeed` by `entryKey(items[0])`):
  - Renders one compact bordered container (`rounded-lg border border-line/80 bg-surface overflow-hidden divide-y divide-line/50 [overflow-anchor:none]`, `data-testid="tool-call-list"`).
  - Local `showAll` boolean state (`false` by default).
  - When `items.length > DEFAULT_VISIBLE_TOOL_GROUP_SIZE`:
    - Renders a top toggle button (`data-testid="tool-group-toggle"`, `aria-expanded={showAll}`):
      - Collapsed: `<ChevronRight className="size-3.5 shrink-0" aria-hidden />` + `tn(hiddenCount, '%d earlier tool call', '%d earlier tool calls', hiddenCount)`.
      - Expanded: `<ChevronDown className="size-3.5 shrink-0" aria-hidden />` + `t('Hide earlier')`.
      - Calls `onBeforeExpand()` when expanding so scroll auto-follow releases cleanly.
    - Visible items = `showAll ? items : items.slice(-DEFAULT_VISIBLE_TOOL_GROUP_SIZE)` (rolling most recent 6!).
  - Renders each visible item as a compact `ToolCard` row (`compact` mode):
    - Keeps `data-testid="tool-card"` on each item and `data-testid="tool-card-body"` on its expanded detail panel.
    - Touch-friendly height (`min-h-9 sm:min-h-8`), clean hover state, colored status dot, monospace summary (`truncate`), up to 3 diffstat chips, duration, optional `trimmed` badge, and rotating `ChevronDown`.
    - Clicking any item calls `onBeforeExpand()`, expands inline right under that row, and uses existing `useToolDetail(sessionId, entry.stable_id, toolDetailVersion(entry), expanded)` + `ToolDetailBody` to load full input/output/diffs/errors on demand (with loading, retry, cache, and unavailable states!).
- Update `web/src/features/conversation/TranscriptFeed.tsx`:
  - Read `inlineTools = useSessionStore(state => state.meta?.tool_output === 'inline')`.
  - Memoize grouping of `entries` into render segments: when `!inlineTools`, coalesce consecutive entries with `entry.role === 'tool' && entry.tone !== 'approval'` into a `ToolCallList` segment keyed by `entryKey(items[0])`. Keep `inlineTools`, non-tool rows, and `approval` tool rows as individual `TranscriptRow` items.
- Update `web/src/features/conversation/__tests__/tool-card.test.tsx` (and add `tool-call-list.test.tsx`) to cover rolling 6-item display, expand/collapse arrow, yellow/gray/red status coding, per-item detail fetch on click, inline mode unchanged, and approval separation.
- Rebuild embedded web assets via `cd web && npm run build` (updates `go/internal/server/data/web/dist`) and verify Electron Desktop via `cd desktop && npm run typecheck && npm run build`.

### Milestone 4: Localization, Validation, Review, Push, and Install

- Run `go run ./scripts/l10ncheck --update` in `go/` and `npm --prefix web run l10n -- --update` from repo root.
- Add idiomatic Spanish (`es.json`), French (`fr.json`), and Brazilian Portuguese (`pt-BR.json`) translations for all new strings in both catalog directories, then re-run both checks until both exit 0 cleanly.
- Run full validation across Go, Web, Desktop, and Playwright E2E, pass `request_review`, push to `origin/master`, and install locally via `./scripts/install.sh`.

## Concrete Steps

All commands run from `/home/jonathan/Projects/mjolnir/.mj/clones/3b29d8633fb3eff90ee8e8ba4407d605`:

    cd go && TZ=UTC ./scripts/go-dev test ./internal/client ./internal/chat ./internal/tui ./internal/server
    cd go && go run ./scripts/l10ncheck
    cd web && npm run typecheck && npm test && npm run l10n && npm run build
    cd desktop && npm run typecheck && npm run build
    cd go && ./scripts/go-dev build ./... && GOOS=windows ./scripts/go-dev build ./... && GOOS=darwin ./scripts/go-dev build ./...

## Validation and Acceptance

- **Go client & TUI**: `TZ=UTC ./scripts/go-dev test ./internal/client ./internal/chat ./internal/tui ./internal/server` passes with new tests covering mixed-status chronological grouping, rolling 6-item window, expand/collapse toggle, in-place individual detail expansion and async hydration, and `AwaitingApproval` separation.
- **Web & Desktop**: `cd web && npm run typecheck && npm test && npm run l10n && npm run build` and `cd desktop && npm run typecheck && npm run build` pass with zero errors, and new unit tests prove rolling 6-item display, expand/collapse arrow, yellow/gray/red status coding, and per-item detail fetch on click.
- **Playwright deterministic E2E**: `tests/e2e/web` conversation scroll and tool-card tests pass against the rebuilt web bundle.
- **Localization**: Both `go run ./scripts/l10ncheck` and `npm --prefix web run l10n` exit 0 with zero missing or malformed translations.

## Idempotence and Recovery

All changes are pure presentation/projection updates with no database schema migrations or destructive state changes. Rebuilding `web/` overwrites `go/internal/server/data/web/dist` idempotently. Updating TUI goldens is deterministic via the golden update path after inspecting every diff line.

## Artifacts and Notes

Reference reconnaissance reports:
- `.mj/agents/b4cf4021336eeafe7820271a9fbe75e4/tool-call-transcript-map.md`
- `.mj/agents/c98ac1e268543e1a824878cbc554d55a/frontend-tool-call-map.md`

## Interfaces and Dependencies

In `go/internal/client/transcript.go`:

    const DefaultVisibleToolGroupSize = 6

    type EntryCollapse struct {
        Kind EntryCollapseKind
        End  int
        Head int // owning EntryCollapseSummary index when Kind == EntryCollapseHidden
    }

    func CollapsedStreakEntries(members []core.ChatEntry) []core.ChatEntry

In `go/internal/chat/theme.go`:

    type Glyphs struct {
        ...
        DisclosureClosed string // "▸" (Unicode) / ">" (ASCII)
    }

In `web/src/features/conversation/ToolCard.tsx`:

    export const DEFAULT_VISIBLE_TOOL_GROUP_SIZE = 6;
    export interface ToolCallListProps {
        items: BrowserTranscriptEntry[];
        sessionId: string;
        onBeforeExpand: () => void;
    }
    export const ToolCallList: React.NamedExoticComponent<ToolCallListProps>;
