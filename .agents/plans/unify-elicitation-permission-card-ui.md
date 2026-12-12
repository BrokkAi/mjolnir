# Unify Elicitation and Permission Requests onto the Card UI

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan is governed by `.agents/PLANS.md` in this repository.

## Purpose / Big Picture

After this change, every interactive request waiting on a person—whether created by `propose_decision` (Decision Cards and Review Check-ins), an ACP tool permission prompt (`ToolPermission != nil`), or an ACP elicitation question/form (`ElicitationRequest`)—uses one unified **Card UI** across both **Priority → Decisions** and **in-chat Conversation**, in both the **Web UI** (`web/`) and the **Go TUI** (`go/internal/chat` and `go/internal/tui`).

Concretely, a user sees:

1. **One Card visual language** for `Decision`, `Review check-in`, `Permission`, and `Question` cards—no nested card-inside-dock-inside-card in Web Priority → Decisions, no duplicate `Approve`/`Deny`/`Skip` permission banner above an identical option list, and no double-bordered modal box inside the TUI Decisions stream or replacing the chat composer.
2. **One interaction model ("same as decisions")** for Decision Cards, Permission Cards, and Single-Select Question Cards: numbered options (`1..N`) with `Recommended` pills and keyboard selection (`Ctrl/Cmd+1–9` in Web, `Alt+1–9` or `↑/↓` + `Space` in TUI); selecting an option highlights it and never auto-submits; no option is pre-selected on `single_select` / permission cards so accidental `Enter` or stray clicks never approve a tool call; explicit `Confirm selection` (Web) / `Confirm option N` or `Enter` (TUI) submits (or advances a multi-step form). Multi-select, boolean, text (including secret masking/reveal), integer, number, and all `custom_answer_for` companion roles (`alternative`, `alongside`, `detail`) remain fully supported inside the same Card chrome.
3. **Priority → Activity untouched** in both Web and TUI. Web `NotificationItem.tsx` and the Activity tab of `NotificationsView.tsx` remain untouched. TUI `PriorityTabActivity` continues routing ordinary notification cards through `addNotificationCard` with its existing header, chaining, prose previews, quick reply, message navigation, and buttons.
4. **All `propose_decision` async capabilities preserved.** Decision Cards retain `Recommendation`, `Summary`, `Evidence` (Markdown and tables), expandable `ContextQA`, Quick Reply notes, `Dismiss` (except review check-ins), and async delivery while the agent keeps working.

## Progress

- [x] (2026-12-10 20:15 CST) Clarified exact user scope: keep `propose_decision`, leave Priority → Activity untouched in both Web and TUI, replace in-chat elicitation UI with the unified Card UI in both Web and TUI, and use the same select-then-Confirm interaction as Decision Cards for permissions and single-select questions.
- [x] (2026-12-10 20:19 CST) Completed read-only reconnaissance of both Go (`go/internal/core`, `go/internal/chat`, `go/internal/tui`) and Web (`web/src/features/notifications`, `web/src/features/elicitation`, `web/src/features/conversation`).
- [x] (2026-12-10 20:25 CST) Authored this ExecPlan at `.agents/plans/unify-elicitation-permission-card-ui.md`.
- [x] (2026-12-10 20:41 CST) Milestone 1 implementation & Web validation complete (`web l10n`, `typecheck`, `build`, 33/33 files / 350/350 Web tests passing); ready for review and push.
- [x] (2026-12-10) Milestone 1 Round 4 fix: the Go elicitation parser no longer synthesizes select defaults (see Decision Log).
- [x] (2026-12-11) Milestone 1 Round 9: removed the full-screen elicitation view (phone dock, auto-open sheet, `Expand`, `Peek transcript`); every viewport shows the inline card. Go chat never starts a permission with an option picked (see Decision Log).
- [x] (2026-12-11) Pushed to origin/master through 9d6b8781c (Milestone 1 and its review rounds). Separately pushed (user request): terminal Priority Activity and Decisions list the newest card at the bottom (through af76c2ffa).
- [ ] (2026-12-11, refreshed) Milestone 2 status before it starts: already landed in go/internal/chat during Milestone 1 review: permissions start unpicked (02b8eb3e8), the parser no longer synthesizes defaults, Enter never picks (3bf38929c), permissions pick on purpose with ↑/↓ and the wheel moving only the cursor (15dad5af9), and a double-click confirms only after a completed second click (5c1949193). The remaining Milestone 2 steps are below.
- [x] (2026-12-11) Milestone 2 implemented (Alt+1–9, pick-on-purpose for every single-select, Decline / Next / Confirm option N / Cancel turn, numbered rows with the recommended marker, PERMISSION/QUESTION badges, borderless addElicitationCard on Priority → Decisions, translations); in review.
- [x] (2026-12-11) Milestone 2 pushed to origin/master (merge a0198f191) after 15 review rounds; the user chose to ship with these tracked: #2058 (paging the message scrolls the question away in short prompts), #2065 (clicks on a free-text row or Next/Previous don't arm the quick-second-click guard), #2066 (the guard can swallow a release whose press a control captured).
- [x] Milestone 2: Implement, validate, review, and push the **Go TUI & `go/internal/chat` Unified Card UI** slice (`go/internal/chat`, `go/internal/tui`, Go l10n catalogs, and goldens).
- [x] (2026-12-11) Milestone 3 done: installed from cd83a7c77 with MJ_GO_OPTIMIZE=1 scripts/install.sh plus the two macOS workers built through mj_go_build; go version -m shows vcs.revision cd83a7c77, vcs.modified=false and no dev -gcflags on all 7.
- [x] Milestone 3: Install all 7 optimized local binaries into `/home/jonathan/.local/bin/` and verify `go version -m` across all 7 binaries.

## Surprises & Discoveries

- Observation: Real ACP tool permission requests constructed by `go/internal/worker/acp_drive.go:522-551` already carry a required `single_select` field (`id: "choice"`, `title: "Permission"`, `oneOf: options` such as Allow once / Allow always / Reject once) alongside `ToolPermission: &core.ToolPermissionForm{Skip: answers.skip != nil, ToolCallID: &toolCallID}`.
  Evidence: `go/internal/worker/acp_drive.go:522-551` and `go/internal/core/elicitation.go:1270-1282`.
  Impact: The legacy Web `ElicitationSheet.tsx:230-270` drew a separate `permissionBanner` with `Approve` / `Deny` / `Skip` buttons right above the `Permission` radio list AND a `Submit` / `Decline` / `Cancel` footer below it, duplicating every action. Removing that banner and rendering the `choice` options with the unified Decision-Card option rows + single footer (`Confirm selection`, `Decline`, `Cancel`) deletes the duplication cleanly.
- Observation: `core.ElicitationRequestFromACPParams` (`go/internal/core/elicitation.go:1274-1281`) always synthesizes `Default` on every `single_select` field (the first recommended option, or `options[0]` if none is recommended) even when the agent provided no schema default—including on tool permissions.
  Evidence: `go/internal/core/elicitation.go:1274-1281`.
  Impact: Because the wire payload cannot distinguish an explicit schema default from the parser-synthesized `options[0]`, both Web (`defaultValueFor`) and Go chat (`defaultValue`) must leave `single_select` initially unselected (matching Decision Cards and existing Claude `alongside` behavior) while still surfacing explicit `(Recommended)` option titles as a `Recommended` badge. This prevents accidental `Enter` / `Confirm` approvals without modifying `core` wire schemas or breaking protocol compatibility.
- Observation: In TUI Priority → Decisions (`go/internal/tui/priority_cards.go:196, 354`), the deck deferral button is already named `Skip` (`CommandIdNotificationSkip`), whereas `ToolPermissionForm.Skip` maps to the harness response `{ action: "decline" }` (one-time rejection without stopping the turn).
  Evidence: `go/internal/tui/priority_cards.go:196, 354`, `go/internal/core/elicitation.go:128, 336-341`, `go/internal/worker/acp_drive.go:596-599`.
  Impact: Labeling `{ action: "decline" }` consistently as `Decline` (enabled whenever `OffersSkip()` is true, with tooltip/help noting it rejects one tool call once without stopping the turn) and `{ action: "cancel" }` as `Cancel` / `Cancel turn` eliminates any ambiguity with Priority → Decisions' deck-level `Skip` (defer) button.
- Observation: In Go, `go/internal/tui` imports `go/internal/chat`, while `go/internal/chat` cannot import `go/internal/tui`. Also `go/internal/chat` already owns `elicitationDialog`, multi-surface geometry (`ElicitationSurfaceConversation` + `ElicitationSurfaceNotification`), `SelectElicitationRequest`, `ElicitationSubmissions`, and both `DrawIn` (Conversation) and `DrawElicitationIn` (Priority).
  Evidence: `go/internal/chat/chat_elicitation.go:583-614`, `go/internal/chat/chat_active_surfaces.go:37-186`, `go/internal/tui/priority_cards.go:319-420`.
  Impact: Shared Go Card UI presentation/rendering for elicitations and permissions belongs in `go/internal/chat` (exposed with a borderless card-body mode for Priority → Decisions alongside the framed Conversation card mode), while `go/internal/tui` adds a clean `addElicitationCard` path exclusively for `PriorityTabDecisions` and leaves `addNotificationCard` for `PriorityTabActivity` untouched.
- Observation: `wiretypes.CardForm` (`go/internal/wiretypes/runtime_feed.go:863-868`) carries `Source`, `RaisedAtMs`, `RequestID`, and `Message`, without a `ToolPermission` boolean.
  Evidence: `go/internal/wiretypes/runtime_feed.go:863-868`.
  Impact: No daemon/wire protocol change is needed. In Web, `InlineElicitationCard` already resolves `activeRequest` from `sessionsById` detail and reads `activeRequest.tool_permission`; before detail loads, it shows `Question`. In TUI, `DashboardState` already caches `sessionDetails`, `sessionReviewsField`, and `activeChat`, so it can inspect the matching `ElicitationRequest.ToolPermission` directly to show `PERMISSION` vs `QUESTION`, falling back to `QUESTION` until detail arrives.

## Decision Log

- Decision: Split delivery into two independently reviewed, pushed milestones (Milestone 1: Web Unified Card UI; Milestone 2: Go TUI & `go/internal/chat` Unified Card UI) followed by Milestone 3 (local 7-binary optimized install), rather than one mega-commit touching both TypeScript and Go.
  Rationale: Keeps review diffs focused and small, avoids compounding review rounds across two unrelated stacks, and lands the Web improvement on `origin/master` immediately once clean.
  Date/Author: 2026-12-10 / Parent orchestrator.
- Decision: Keep `tool_permission` single-select fields initially unselected (unless restored from a saved draft) in both Web and TUI, while preserving explicit `field.default` on non-permission `single_select` forms (and leaving `alongside` / no-default single-selects unselected). Also preserve native radio-group semantics and `aria-describedby` consequence/description associations in Web `ActionCardOption`.
  Rationale: Prevents accidental permission approvals on `Enter` or stray clicks (even though `core/elicitation.go` synthesizes `Default = options[0]` on ACP permission schemas) without discarding explicit defaults requested on ordinary optional/required single-select forms. Clicking or navigating an option still never auto-submits; explicit Confirm/Enter is always required.
  Date/Author: 2026-12-10 / Parent orchestrator (refined after Milestone 1 Round 1 review).
- Decision (superseded 2026-12-11 by "Use the inline card on every viewport" below): Keep `ElicitationDock` only for collapsed phone (`<640px`) Conversation view; remove the redundant desktop `ElicitationDock` banner above the inline card in Conversation and never render `ElicitationDock` or nested card borders inside Priority → Decisions.
  Rationale: Eliminates the double-framed card-inside-dock-inside-card layout in Priority → Decisions and the redundant stacked banner above the inline card on desktop Conversation, while preserving phone Conversation's auto-open full-height sheet + `Peek transcript` workflow so mobile transcripts stay usable.
  Date/Author: 2026-12-10 / Parent orchestrator.
- Decision: Use `Decline` for `{ action: "decline" }` (enabled when `OffersSkip()` is true) and `Cancel` for `{ action: "cancel" }`, and add `Decline` support to the Go `chat` elicitation card controls as well.
  Rationale: Keeps Web and TUI feature-equivalent for one-time tool permission rejections without stopping the turn, avoids colliding with Priority → Decisions' deck-level `Skip` (defer) button, and keeps `core.ElicitationRequest.ValidateResponse` / `HarnessResponse` untouched.
  Date/Author: 2026-12-10 / Parent orchestrator.
- Decision: Leave Priority → Activity completely untouched in both Web (`NotificationItem.tsx` + Activity tab of `NotificationsView.tsx`) and Go TUI (`addNotificationCard` when `PriorityTab() == PriorityTabActivity`).
  Rationale: Explicitly directed by the user ("leave Activity alone in both WUI and TUI").
  Date/Author: 2026-12-10 / Parent orchestrator.

- Decision: Keep Conversation's pending elicitation queue sequential (displaying the `1 of N` count badge and keeping `activeId` stable across incoming queue reorders, without `‹`/`›` out-of-order request switcher buttons).
  Rationale: Approved by the user (`drop_switcher`) at the Milestone 1 Round 3 review check-in. Eliminates out-of-order modal/async-submit handoff races structurally while preserving the unified Card UI, select-then-Confirm interaction, `1 of N` count badge, and sequential phone auto-open handoff.
  Date/Author: 2026-12-10 / User decision (`dec_aafc7abe10332bac8ab60c8f46cbf37a`).
- Decision: Stop synthesizing select defaults in `core.ElicitationRequestFromACPParams`: a `single_select` without a schema `default` now has `Default == nil` (not the "(Recommended)" or first option), a `multi_select` without one has an empty default (not its "(Recommended)" options), and Go chat no longer preselects the first option.
  Rationale: Milestone 1 Round 4 review found the Web card treated the parser's fallback as an explicit default, enabling Confirm (and Ctrl+Enter) for a choice the operator never made. Removing the fallback at its one owner lets every surface trust `default` as the agent's own and follow select-then-Confirm; "(Recommended)" still shows in the option title. Supersedes the Surprises entry about synthesized defaults.
  Date/Author: 2026-12-10 / Parent orchestrator.
- Decision: Use the inline card on every viewport. Delete the full-screen `variant="modal"`, the phone `ElicitationDock` and auto-open, the desktop `Expand` button and `Peek transcript`; Conversation renders `variant="conversation"` above the composer on phones and desktops alike.
  Rationale: Rounds 8 and 9 both found focus and scroll defects that existed only in the full-screen view (autofocus scrolling a long command out of sight versus a scroll reset leaving focus mid-card). The user chose to drop the view rather than keep patching it. Cost: a waiting question no longer takes over a phone screen.
  Date/Author: 2026-12-11 / User decision (`dec_37b172b7aa57829b7bf16d1ecdce318a`, "Just use the inline view everywhere").
- Decision: Go chat ignores a `single_select` default on a tool permission form, as the Web card's `initialValues` does.
  Rationale: A permission is always picked on purpose. Workers before 6fefea316 still send every permission form a synthesized default, which would otherwise start the terminal prompt on "Allow".
  Date/Author: 2026-12-11 / Parent orchestrator (Round 9 finding).
- Decision: The conversation card is one scrollport with its action footer in normal flow at the end, not pinned.
  Rationale: Rounds 10–12 each found pinned parts of the bounded card competing for height on short viewports (body squeezed to nothing, a negative height cap, a sticky footer covering the question). With nothing pinned, the footer shares the scrollport with the question and cannot cover it. Cost: on a long request the user scrolls the card to Confirm (Ctrl/Cmd+Enter still works anywhere in it). The composer's overridden keyboard padding is a separate, older defect (#2028).
  Date/Author: 2026-12-11 / User decision (`dec_d30dd9fbb50c3818f1598439c0def871`, `unpin_footer`).
- Decision: Terminal permission prompts pick on purpose, through the existing `picksOnPurpose` rule: ↑/↓, Home/End and the wheel move only the cursor, Space or a click picks, Enter confirms. The mouse keeps working: a click picks, a double-click picks and confirms, the wheel moves through the options.
  Rationale: Round 18 found the wheel (and the arrows) picking a permission, so Enter could approve an option the user only scrolled past ("don't ask again" in the test). The old preselected Allow had masked it. The short-pane layout limit found in the same round is #2029.
  Date/Author: 2026-12-11 / User decision (`dec_3bca636cd95da39d6e3f5d8009f19572`, "but i want mouse to keep working").
- Decision: Terminal prompts have no double-click confirmation. A click picks (repeat clicks on the same option within the double-click interval count once), and only Enter or an activation of Confirm/Next sends; the shared choice list's mouse activation is consumed as a pick. A quick second click near the first that lands on an action button reflowed under the pointer is absorbed.
  Rationale: Double-click-to-confirm drew review findings in Milestone 2 rounds 3, 5, 8 and 12, each a way to confirm or approve something the user did not choose (reflow, drift, a reflowed Confirm, clear-then-re-pick on one row). The mouse still picks and confirms with a click on Confirm.
  Date/Author: 2026-12-11 / User decision (`dec_8abc0411ce86bee8d210bdf610dc6907`, `drop_double_click`).
- Decision: A Decisions preview whose conversation is not loaded yet does not replay clicks into the form once it loads. A click there makes the card active and visibly starts loading it. Picks happen once the live form appears. Only one record of the latest click carries over, its position and original press time, so a quick second click that lands on a reflowed Confirm/Decline after loading is still absorbed.
  Rationale: Review rounds 8 and 9 found bugs only in the loading-time click queue: a second click replaced the first, a double-click was replayed as two toggles, and moving to another card dropped queued picks. Every one came from carrying input across the attach boundary, so removing the carry-over removes the category. Cost: an option clicked during the short load has to be clicked again. Rejected: editing a dashboard-owned offline draft, which would make a second owner of drafts with its own double-click and navigation rules.
  Date/Author: 2026-12-12 / User decision (`dec_ebed1139b15410e1b36c28417c8d609b`, `drop_loading_picks`).
- Decision: The dashboard owns each click from press to release. It classifies every real left press once, at the point where it hands mouse events to controls, including the replay of a stationary text-selection release. The release follows that decision however far it drifts. A press on a Decisions preview belongs to the preview, so neither its release nor its replay reaches the live form. When a card's preview gives way to its live form, other clicks on that card are ignored for the double-click interval, measured from the preview click and never extended. This replaces the position-based guard on the preview-to-form handoff. Preview text is stored as logical lines so copying it keeps soft wraps.
  Rationale: Review rounds 7, 10, 11 and 12 each found another way for a quick second click to land on a Confirm or Decline that reflowed under the pointer as the live form replaced the preview: a replayed selection release that skipped the guard, and drift past the one-cell rule. Each patch closed one route, so ownership moves to one decision per gesture. Cost: a deliberate click on that card's new form within about half a second of the preview click is ignored.
  Date/Author: 2026-12-12 / User decision (`dec_af248261b85d9e15dbd604de1d7d50ce`, `gesture_ownership`).
- Decision: Keep one-click picks on Decisions previews and fix the round-15 findings in place. Cancelling pointers (a shortcut, focus loss or a dialog opening) also cancels a held preview press; its release is still owned and does nothing. A click on a preview option counts as a repeat only if the earlier click actually picked it.
  Rationale: Both findings were small and sat inside the gesture-ownership design. Rejected: previews that only open their card, which would make every pick on an inactive card take two clicks at least the double-click interval apart and remove mouse picks in panes too short for the live form.
  Date/Author: 2026-12-12 / User decision (`dec_fb0ab61beb428277ae949b779b7685cf`, `fix_in_place`).
- Decision: Decisions previews are pictures only. An inactive card's question is drawn by the live form's code, inert, with no option targets; a click anywhere on it opens that card's live form, the only place to answer. A click on the active card's preview (pane too short, or conversation loading) does nothing. Click ownership from press to release, the same-card follow-up window and pointer cancellation stay. This supersedes the one-click preview picks kept on 2026-12-12 (`fix_in_place`).
  Rationale: The preview had become a second implementation of the live form (option picks through a press-time request copy, repeat-click records, short-pane picks, scroll keeping), and review rounds 13 to 18 found bugs in that copy. The user's note: the preview/live distinction means implementing live twice. Cost: answering an inactive card takes a second click. Rejected for now: every question live with no previews, which needs several live forms and per-card keyboard focus in the dashboard.
  Date/Author: 2026-12-12 / User decision (`dec_742b7c766c9200b07ad40cd608b0dcae`, `picture_previews`).
- Decision: When the active Decisions card's live form replaces its preview (its conversation attached, or the pane grew enough), the view scrolls once, as little as the live form itself needs to be wholly in view (not the card heading or footer), unless the person scrolled in the same frame. The handoff is detected once per frame from the final layout.
  Rationale: Review round 21 found that a person who scrolled into a tall loading preview could be left with only the card's footer in view once the shorter live form arrived, and the form draws only when wholly in view. Rejected: the active card showing only "Loading form…" while it loads, which shrinks and regrows every card opened and leaves the pane-resize case open.
  Date/Author: 2026-12-12 / User decision (`dec_5a8062949d50b9f95bda68afc997fbcf`, `reveal_on_handoff`).

## Outcomes & Retrospective

To be updated at the completion of each milestone and at task completion.

## Context and Orientation

### Web UI (`web/src/`)

- `web/src/features/notifications/DecisionCardItem.tsx` renders Decision Cards (`Decision` / `Review check-in`). It uses a single `<article>` card (`rounded-2xl border bg-surface p-4`), pill badges, numbered full-width option buttons (`1. Label`, `Recommended`, `⌘1 / Ctrl+1`, `aria-pressed`), `Ctrl/Cmd+1–9` keyboard selection, explicit `Confirm selection` button, expandable `ContextQA`, Quick Reply note form, `Dismiss` (omitted on review check-ins), and `Open Session ↗` / `Resume`.
- `web/src/features/notifications/InlineElicitationCard.tsx` hosts pending elicitations inside **Priority → Decisions**. It resolves the holder session (`notification_card.holder ?? form_holder ?? row.id`), handles reviewer `review.<role>.<inner>` fallback to the direct reviewed parent (`holderRow.subagent_parent_id`), triggers lazy/stale detail fetches via `ensureSessionDetail` without unmounting live editors during refresh, and currently wraps `<ElicitationHost>` inside a second `<article>` card.
- `web/src/features/notifications/NotificationsView.tsx` renders the `Decisions` tab (lines 372–483: per-session groups containing `DecisionCardItem` and `InlineElicitationCard`) and the `Activity` tab (lines 484–525: `NotificationItem` and `DecisionCardItem`). The `Activity` tab and `web/src/features/notifications/NotificationItem.tsx` are **out of scope and must not be modified**.
- `web/src/features/elicitation/` contains:
  - `ElicitationHost.tsx`: mounted by `web/src/features/conversation/ConversationView.tsx` above the composer (and currently also by `InlineElicitationCard.tsx`). Manages `visible` pending requests filtered against `useUiStore.elicitationSubmissions`, canonical `elicitationSubmissionKey(session.id, active.id)`, phone auto-open modal state, Back/Escape layer registration, and stream pruning via `pruneElicitationSubmissionsForSessions`.
  - `ElicitationSheet.tsx`: the legacy elicitation/permission UI with its separate `permissionBanner` (`Approve`/`Deny`/`Skip`) and `Submit`/`Decline`/`Cancel` footer.
  - `ElicitationDock.tsx`: the compact banner with `Answer` button.
  - `ElicitationField.tsx`: field controls for `text` (with `secret` eye toggle), `integer`/`number`, `boolean`, `single_select`/`multi_select` (with `OptionPreview` expand/collapse), and `CompanionField` (`alternative`, `alongside`, `detail`).
  - `elicitationLogic.ts`: pure question grouping (`buildQuestions`), defaults (`defaultValueFor`, `initialValues`, `mergeDraftValues`), companion visibility/semantics, validation (`validateQuestion`, `validateRequest`, `firstInvalidStep`), ACP payload assembly (`buildContent`, `acceptResponse`), and `splitRecommended`.
  - `elicitationDrafts.ts`: single-owner draft persistence (in-memory including secrets; `sessionStorage` excluding secrets; canonicalized across reviewer projections; cleared on submit/sign-out).
- `web/src/stores/useUiStore.ts` owns `decisionDrafts` and `elicitationSubmissions` (`submitting` / `answered` / `error`) keyed canonically by `elicitationSubmissionKey(sessionId, requestId)`.
- `go/internal/server/data/web/dist/` holds the embedded production Web bundle built by `npm --prefix web run build`.

### Go TUI & Chat (`go/internal/`)

- `go/internal/core/elicitation.go` owns the wire/domain `ElicitationRequest`, `ToolPermissionForm`, `ElicitationField`, `ElicitationFieldKind`, `ElicitationOption`, `ElicitationAction` (`accept`, `decline`, `cancel`), `ElicitationResponse`, `OffersSkip()`, `ValidateResponse`, and `HarnessResponse`. **No wire or core schema changes are needed.**
- `go/internal/chat/chat_elicitation.go` owns `elicitationDialog`, per-surface views (`ElicitationSurfaceConversation` and `ElicitationSurfaceNotification`), `ElicitationDraft` save/restore (used across restarts and upgrade handoffs), key/mouse/wheel input, validation, and rendering (`renderElicitationIn`, `renderElicitationAt`, `renderElicitationBody`, `elicitationFocusContent`).
- `go/internal/chat/chat_active_render.go` (`:76-107`) renders an active elicitation in Conversation below a shrunk transcript, replacing the composer band.
- `go/internal/chat/chat_active_surfaces.go` owns `ActiveChat.DrawIn`, `ActiveChat.DrawElicitationIn`, `ActiveChat.ElicitationHeight`, `ActiveChat.SelectElicitationRequest` (including reviewer `review.<role>.<inner>` fallback into `turnReviews`), and surface-aware mouse/wheel/pointer queries.
- `go/internal/chat/chat_remote.go` (`:95-280`) owns canonical keys and shared `ElicitationSubmissions` across chats.
- `go/internal/tui/decision_cards.go` owns `decisionPaneState`, Decision Card body layout (`buildDecisionBody`), `Alt+1–9` option selection, `Alt+q 1–9` context Q&A, `Confirm option N`, Quick Reply notes, and status hints (`decisionStatusText`).
- `go/internal/tui/priority_view.go` (`:218-261`) lays out the Priority stream (`grouped := dashboard.PriorityTab() == PriorityTabDecisions`).
- `go/internal/tui/priority_cards.go` owns `addDecisionCard`, `addNotificationCard`, and `addFormBlock`.
- `go/internal/tui/notifications_pane.go` owns `NotificationFormSession`, `HandleNotificationFormEvent`, `notificationFormHandlesEvent` (which already forwards `Alt+1–9`, `↑/↓`, `Space`, `Enter`, `Tab`, `Esc`, and text editing to the active inline elicitation), and `syncSharedElicitationSubmissions`.

## Plan of Work

### Milestone 1: Web Unified Card UI

1. **Extract shared Card UI primitives (`web/src/components/ActionCard.tsx`):**
   - Export `CARD_BUTTON_CLASS` (`min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50`) and `CARD_PRIMARY_BUTTON_CLASS` (`min-h-10 rounded-lg bg-accent px-4 text-sm font-semibold text-accent-fg disabled:opacity-50`).
   - Export `ActionCardBadge` with tone variants: `accent` (`border-accent/50 text-accent`, used for `Decision` and `Question`), `warn` (`border-warn/50 bg-warn/10 text-warn`, used for `Review check-in` and `Permission`), and `muted` (`border-line text-muted`, used for step/queue pills).
   - Export `ActionCardOption` rendering a numbered Decision-style option button (`index` 0-based shown as `1.`, `label`, optional `recommended` pill via `tc('decision option', 'Recommended')`, shortcut hint `⌘N / Ctrl+N` for `index < 9`, optional `description` rendered as compact Markdown or muted text, optional `preview` with collapsible long preview toggle, `aria-pressed={selected}`, `border-accent bg-accent/10` when selected and `border-line` when unselected, optional multi-select checkbox indicator when `multiple` is true). Ensure clicking an inner `Expand preview` / `Collapse preview` button does not trigger option selection (stop propagation / keep toggle outside or guarded as in `ElicitationField.tsx:99-108`).
   - Export `ActionCardShell` (`<article tabIndex={0}>` with `rounded-2xl border bg-surface p-4` and active accent ring `border-accent/60 ring-1 ring-accent/40` vs `border-line`).

2. **Adopt shared Card primitives in `web/src/features/notifications/DecisionCardItem.tsx`:**
   - Replace inline badge, article shell, and option button markup with `ActionCardShell`, `ActionCardBadge`, `ActionCardOption`, and `CARD_BUTTON_CLASS`, preserving 100% of `DecisionCardItem` behavior, DOM semantics, `Ctrl/Cmd+1–9` selection, `Confirm selection`, `ContextQA`, Quick Reply, `Dismiss`, `Open Session ↗`, and `Resume`.

3. **Unify selection defaults in `web/src/features/elicitation/elicitationLogic.ts`:**
   - Change `defaultValueFor` for `single_select` to return `undefined` (nothing pre-selected on initial render; `mergeDraftValues` continues restoring any user-selected value from a saved draft). Multi-select, boolean, text, integer, and number defaults remain unchanged.
   - Keep `buildQuestions`, companion roles (`alternative`, `alongside`, `detail`), `validateQuestion`, `validateRequest`, `buildContent`, `acceptResponse`, and `splitRecommended` intact.

4. **Replace `ElicitationSheet.tsx` with unified `web/src/features/elicitation/ElicitationCard.tsx`:**
   - Render inside `ActionCardShell` (for `variant="inline"` inside Priority → Decisions without bounded inner height; and for `variant="conversation"` inside Conversation as one scrollport, `max-h-[70dvh] min-h-0 overflow-y-auto` with the actions at the end of the content, shrinking with the conversation's flex column on short viewports). The full-screen `variant="modal"` was removed on 2026-12-11 (see Decision Log).
   - **Header strip:**
     - `ActionCardBadge` with `Permission` (`warn`) when `request.tool_permission != null`, or `Question` (`accent`) when `request.tool_permission == null`.
     - Optional `headerMeta` (supplied by `InlineElicitationCard` in Priority → Decisions: workspace name, session title, relative age, live working/idle/suspended status) so Priority → Decisions has **one** header strip on **one** card shell.
     - Queue badge `1 of N` when `pendingTotal > 1` (sequential queue, keeping `activeId` stable across incoming reorders).
     - Step badge (`Step X of Y` + `N unanswered`) when `questions.length > 1`.
   - **Headline & body:**
     - `h2` (`text-lg font-semibold text-fg`): `request.title || (request.tool_permission ? t('Tool permission') : t('Input needed'))`.
     - `MarkdownContent` for `request.message` (compact) and optional muted `request.description`.
     - When `request.tool_permission != null`: concise muted 1-line guidance (`offersSkip ? t('Choose an option and confirm. Decline refuses this call once; Cancel stops the turn.') : t('Choose an option and confirm. Cancel stops the turn.')`) — **no separate `permissionBanner` box and no duplicate Approve/Deny/Skip buttons**.
     - Field body:
       - `single_select`: renders options with `ActionCardOption` (numbered `1..N`, `Recommended` pill via `splitRecommended`, `⌘1 / Ctrl+1` hints, Markdown descriptions, collapsible previews). Clicking selects (never auto-submits!). If the companion role is `alternative`, render a numbered `"Other / Custom answer"` `ActionCardOption` (selecting it sets `FREE_TEXT_CHOICE` and reveals the companion text input below). If `alongside`, always show the companion text input directly below the options. If `detail`, show the companion text input when `custom_answer_option` is selected.
       - `multi_select`, `boolean`, `text` (with secret reveal eye toggle), `integer`, `number`: update `ElicitationField.tsx` so `multi_select` uses numbered `ActionCardOption` rows with `multiple` checkboxes and other fields share the card input/error styling.
       - 0-field requests (`questions.length === 0`): concise muted prompt (`t('This request has no fields. Confirm to continue.')`).
   - **Keyboard shortcuts on the card (`onKeyDown`):**
     - `Ctrl/Cmd+1–9` (without `Alt`): when current step is `single_select`, selects option `N` (or `FREE_TEXT_CHOICE` if `N === options.length + 1` on an `alternative` companion); when `multi_select`, toggles option `N`. Guard against `disabled` (`busy || sent`).
     - `Ctrl/Cmd+Enter`: advances or confirms (matching existing input shortcut).
   - **Single unified footer row:**
     - Inline `alert` (error) or `status` message above the buttons (showing submission status `Sending answer…` / `Answer sent.` or validation/action error).
     - Multi-step buttons when `questions.length > 1`: `Back` (disabled on step 0) and `Next` (when `!isLast`).
     - Primary button when `isLast`: `Confirm selection` (or `Confirm` when `questions.length === 0`) in `CARD_PRIMARY_BUTTON_CLASS`. When the request is a single-step required `single_select` with no companion text entered and nothing selected (which includes every tool permission card), disable `Confirm selection` until an option is chosen (or companion text is entered) so visual affordance matches Decision Cards and prevents empty permission clicks; for multi-field / text / number / multi-select / optional forms, keep enabled so clicking triggers full inline field validation as before.
     - `Decline` button (`{ action: 'decline' }`, disabled with explanatory title when `!offersSkip`).
     - `Cancel` button (`{ action: 'cancel' }`, tooltip `t('Stops the current turn')` when `request.tool_permission != null`).
     - Optional `footerExtra` slot (supplied by `InlineElicitationCard` for `Open Session ↗` or `Resume`) rendered inline in the same footer bar.
   - Preserve exact submission guard (`useUiStore.elicitationSubmissions` checked live before `dispatchAction`), draft persistence (`saveElicitationDraft` / `clearElicitationDraft`), secret exclusion from `sessionStorage`, and error retention.
   - Delete `ElicitationSheet.tsx` once replaced by `ElicitationCard.tsx` (leaving no dead duplicate component).

5. **Simplify `ElicitationHost.tsx` and `InlineElicitationCard.tsx`:**
   - `ElicitationHost.tsx` (used in `ConversationView.tsx`):
     - Keeps `visible` queue, stable `activeId` across incoming queue reorders, canonical `requestKey = elicitationSubmissionKey(session.id, active.id)`, and `pruneElicitationSubmissionsForSessions` (phone auto-open and its Back/Escape layer were removed 2026-12-11).
     - On every viewport: renders `<ElicitationCard variant="conversation" ... />` directly above the composer (no dock, no expanded view; see the 2026-12-11 Decision Log entry).
   - `InlineElicitationCard.tsx` (used in `NotificationsView.tsx` **Decisions tab only**):
     - Keeps all holder/reviewed-parent resolution, nested reviewer parent lookup (`holderRow.subagent_parent_id`), `staleDetailIds` refresh, keeping the live card mounted during background refresh, and `pruneElicitationSubmissionsForSessions` effect when detail is present.
     - When `activeDetail && activeRequest && canAnswer`: renders `<ElicitationCard key={elicitationSubmissionKey(activeDetail.id, activeRequest.id)} variant="inline" ... />` directly with `active={active}`, `autoFocus={false}`, `headerMeta` (workspace, session title, relative time, live status), and `footerExtra` (`Open Session ↗` or `Resume`) — **zero outer double-card wrapper, zero `ElicitationHost`, zero `ElicitationDock`**.
     - Note: because `InlineElicitationCard` mounts `ElicitationCard` directly instead of going through `ElicitationHost`, preserve the `pruneElicitationSubmissionsForSessions` effect when `activeDetail` updates and filter out `elicitationSubmissions[submissionKey]?.status === 'answered'` cleanly (or show `"Answer sent."` disabled state until the stream drops the card — wait: check `priority.test.tsx` to preserve the exact expected behavior when an answered request lingers briefly in cached detail before the stream drops it!).
     - When loading / error / suspended / gone: renders `ActionCardShell` with the same header strip (`Permission` if `activeRequest?.tool_permission`, else `Question`), message preview, loading/retry/status note, and `Open Session ↗` / `Resume` button.
   - **Verify Activity untouched:** confirm `git diff` touches ZERO lines in `NotificationItem.tsx` and ZERO lines in `NotificationsView.tsx` Activity tab (in fact `NotificationsView.tsx` should not need changes at all!).

6. **Update Web l10n catalogs, rebuild embedded dist, and update/add Web tests:**
   - Update `web/src/l10n/catalogs/{source,es,fr,pt-BR}.json` so `npm --prefix web run l10n` passes with zero missing/obsolete/untranslated keys.
   - Update existing tests in `web/src/features/elicitation/__tests__/elicitation.test.tsx`, `web/src/features/notifications/__tests__/priority.test.tsx`, `web/src/features/notifications/__tests__/decisions.test.tsx`, and add focused regressions covering:
     - Permission card starts unselected, clicking/Cmd+N selects without submitting, Confirm selection submits `{ action: 'accept', content: { choice } }`, Decline submits `{ action: 'decline' }` (and is disabled when `skip: false`), Cancel submits `{ action: 'cancel' }`.
     - Single-select Question card uses numbered options, `Recommended` badge, `Ctrl/Cmd+1–9`, companion `alternative`/`alongside`/`detail`, and Confirm selection.
     - Sequential multi-request queue (`1 of 2` badge) in Conversation `ElicitationHost`.
     - Priority → Decisions `InlineElicitationCard` renders a single unified card shell (no nested `elicitation-dock` / double card), retains reviewer parent fallback, stale refresh preservation, and shared submission guard across Priority and Conversation.
     - `ConversationView` renders the unified `ElicitationCard` above the composer on every viewport.
     - Activity tab contrast test in `notifications.test.tsx` continues passing untouched.
   - Run `npm --prefix web run build` to update `go/internal/server/data/web/dist/`.
   - Validate, commit, run `request_review` (fixing any findings), merge upstream if needed (re-checking compilation), and push Milestone 1 to `origin/master`.

---

### Milestone 2: Go TUI & `go/internal/chat` Unified Card UI

1. **Unify `elicitationDialog` interaction & state in `go/internal/chat/chat_elicitation.go`:**
   - **Initial selection (`defaultValue`):** (Done: permissions start unpicked and the parser keeps only a schema's own default.) For `ElicitationFieldKindSingleSelect`, start `fieldValueSingle{Selected: nil}` whenever `request.ToolPermission != nil` (no pre-selection on permissions!) or `alongside` / no `Default` is set, while preserving explicit `field.Default` on non-permission non-`alongside` single-select forms. Keep `optionCursors[i]` initialized to the selected/default option index (or `0`) so arrow navigation starts at a sensible row. Retain existing defaults for `multi_select`, `boolean`, `text`, `integer`, and `number`.
   - **Add `Decline` control (`elicitationControlDecline`):**
     - Add `elicitationControlKindDecline` to `elicitationControlKind` (exhaustive switches updated cleanly for `sumcheck` and `golangci-lint`).
     - In `actions()`, emit:
       - Primary button (`elicitationControlSubmit`):
         - On `confirmingUnanswered`: `Confirm`
         - On multi-step non-last page (`currentQuestion+1 < len(displayFields)`): `Next`
         - On single/last page when `single_select` has option `k` selected: `l10n.F("Confirm option %d", k+1)` (matching `addDecisionCard`!)
         - Otherwise: `l10n.T("Confirm")`
         - Enabled when `!d.needsSingleSelection()` (where `needsSingleSelection()` is true iff the current single-select field is required, has `Selected == nil`, and has no non-blank custom companion text).
       - `Previous` (`elicitationControlPrevious`): included when `len(d.displayFields) > 1 || d.confirmingUnanswered`, enabled when `d.confirmingUnanswered || d.currentQuestion > 0`.
       - `Decline` (`elicitationControlDecline`): included when `d.req.OffersSkip()`, enabled = true, returning `&core.ElicitationResponse{Action: core.ElicitationResponseDecline}`.
       - `Cancel` (`elicitationControlCancel`): `l10n.T("Cancel turn")` when `d.req.ToolPermission != nil`, else `l10n.T("Cancel")`, returning `&core.ElicitationResponse{Action: core.ElicitationResponseCancel}`.
     - Preserve backward compatibility in `focusIndex()` and `focusControl()` when loading persisted `ElicitationDraft` values across upgrades.
   - **Decision-Card-identical keyboard & mouse selection:**
     - `Alt+1–9` (on `single_select` or `multi_select`, when not editing text in a focused text input — wait: `Alt+digit` never types printable text in `SingleLineInput`, so handle `Alt+1–9` cleanly on `single_select`/`multi_select` pages!):
       - On `single_select`: selects option `digit-1` (toggling off to `nil` if already selected, matching `decision_cards.go:317-321`, and clearing/activating any attached `detail`/`alternative` custom field!). If `digit == len(options)+1` and an `alternative` custom field exists, activates that custom field!
       - On `multi_select`: toggles option `digit-1`!
     - `↑/↓` moves `optionCursors` without changing `Selected` (deliberate pick everywhere, removing the inconsistent auto-pick on cursor movement). Today `picksOnPurpose` covers permissions and choices beside their own text field; extend it to every single-select.
     - `Space` or single left click on a `single_select` option selects/toggles that option (and never auto-submits!).
     - No double-click confirmation (decided 2026-12-11, superseding the earlier keep-double-click note): a click picks, Enter or a click on Confirm sends; a double-click on an option is one pick, and a quick nearby second click never activates a button reflowed under the pointer.
     - (Done, 3bf38929c) Enter never picks: a required single-select with nothing chosen reports that it is required; an optional one is omitted.
     - `Esc`: on `confirmingUnanswered`, goes back; otherwise cancels (`ElicitationResponseCancel`), preserving existing modal dismiss semantics.

2. **Unify Card rendering in `go/internal/chat/chat_elicitation.go` and `go/internal/chat/chat_active_surfaces.go`:**
   - Add a `splitRecommendedOptionTitle(title string) (string, bool)` helper in `go/internal/chat` (mirroring Web's `splitRecommended` and `core`'s `(recommended)` recognition) so option labels strip `(Recommended)` and append the muted `recommended` marker just like `decision_cards.go:809`.
   - Update `elicitationFocusContent` to draw numbered Decision-Card-style rows:
     - `single_select`:
       - Selected row: `glyphs.Selected + " "` + `ActiveControl()` number (`1`, `2`, ...) + `"  "` + `bold.Patch(Selection(true))` label + optional muted `recommended`.
       - Cursor-focused unselected row: `"  "` + `Accent` bold number + `"  "` + `Accent` bold label + optional muted `recommended`.
       - Unselected row: `"  "` + `Actionable().Add(ModifierBold)` number + `"  "` + bold label + optional muted `recommended`.
       - Indented muted `Description` (`"     " + desc`) and `Preview` below the option (showing descriptions for all options or focused/selected option cleanly without bloating height).
     - `multi_select`: numbered `[ ] 1  Label` / `[✓] 2  Label` rows with `Actionable()` numbers and `recommended` marker.
     - `alternative` companion: numbered `N+1  <custom.Title>` row; `alongside` companion: `✎ <custom.Title>` / `Quick reply:` row with inline `> ` editor; `detail` companion: inline `> ` editor under its selected option.
   - Update status/hint footer (`renderElicitationBody`) to match `decisionStatusText`:
     - Validation error in `ThemePalette().Error`.
     - If option `k` is selected on a `single_select`: `l10n.F("Option %d chosen — Enter or Confirm sends it; Alt+%d clears.", k+1, k+1)` (or `"Option %d chosen — Enter or Next continues."` on intermediate multi-step).
     - If no option selected on `single_select`: `l10n.T("Alt+1-9 or Space choose option · Enter confirms")` (with `PgUp/PgDn scroll` prefix when message overflows, and `Alt+←/→ steps` suffix when multi-step).
   - **Two clean framing modes from ONE shared body renderer:**
     - **Framed Conversation Card (`renderElicitationAt` / `DrawIn`):** draws `Panel(focused)` with a Card badge title/header row inside:
       - ` PERMISSION ` (`Warning`/accent badge) when `req.ToolPermission != nil` or ` QUESTION ` (`FocusControl()` badge) when `req.ToolPermission == nil`
       - Plus bold headline (`req.Title` or `Tool permission` / `Question`) and optional `Step X/Y · Z unanswered` pill when multi-step!
       - Renders `renderElicitationBody` inside, keeping `SurfaceIdElicitationMessage` scrollable & text-selectable.
     - **Borderless Notification Card Body (`DrawElicitationCardIn` + `ElicitationCardHeight` on `ActiveChat`):** renders the exact same `renderElicitationBody` directly into `body` WITHOUT drawing an inner `Panel` box border (recording `renderedArea = &body`, clearing `body`, and updating `dialog.finishSurface()`). Because it has 0 border rows instead of 2, `ElicitationCardHeight(width)` is 2 rows shorter, preserving inline answerability even in compact 7-row Priority panes!
     - Keep `DrawElicitationIn` / `ElicitationHeight` working cleanly for `PriorityTabActivity`'s untouched `addNotificationCard` path (so Activity continues working with zero breakage!).

3. **Add `addElicitationCard` for TUI Priority → Decisions in `go/internal/tui/priority_cards.go` & `go/internal/tui/priority_view.go`:**
   - In `layoutPriorityStream` (`go/internal/tui/priority_view.go`; line numbers have moved, and Decisions now lists the newest card at the bottom):
     - When `entry.decision != nil`: `c.addDecisionCard(...)` (unchanged).
     - When `grouped` (`PriorityTabDecisions`) and `entry.decision == nil`: `c.addElicitationCard(stream, index, entry, index == active)` (NEW!).
     - When `!grouped` (`PriorityTabActivity`) and `entry.decision == nil`: `c.addNotificationCard(...)` (**Activity's card design stays untouched**; only its order changed, at the user's request).
   - `addElicitationCard` lays out an elicitation/permission entry on **Priority → Decisions** visually identically to `addDecisionCard`:
     - **Header row:** badge (` PERMISSION ` in warning badge style if `dashboard.entryIsToolPermission(entry, c.activeChat)` else ` QUESTION ` in `chat.FocusControl()`) + ` workspace · title · age` + right-aligned live status (`● working` / `Suspended — resume to answer`), matching `addDecisionCard` pixel-for-pixel!
     - **Body:**
       - When `active && formRequested && c.activeChat != nil` and `SelectElicitationRequest` matches and `ElicitationCardHeight(c.width)` fits (`c.height >= priorityCardFormMinimum`, where borderless card needs fewer chrome rows so even compact 7-row Priority panes remain answerable inline!): calls `addCardFormBlock` which invokes `activeChat.DrawElicitationCardIn(frame, body, c.focused && !dashboard.ModalOpen())`!
       - Otherwise (inactive card, loading, attach error, failed, suspended, or cramped pane): renders the bold headline (if known) + wrapped message + concise status line (matching `addDecisionCard` / `notificationCardText` guidance without Activity-only quick-reply chrome!).
     - **Footer row:** `Resume` (when suspended) + `Go to Session` + `Skip` (deck deferral), matching `addDecisionCard`'s button row!
   - Ensure `priority_test.go`, `notifications_pane_test.go`, and `TestPriorityScrollbarStaysAtBottomWhenSeekingExpandsInlineForm` continue passing with borderless card form height!

4. **Update Go l10n catalogs, goldens, and tests:**
   - Regenerate/update `go/internal/l10n/catalogs/{source,es,fr,pt-BR}.json` and verify `(cd go/scripts/l10ncheck && go run . ../..)` passes cleanly with zero unused/missing/untranslated keys.
   - Update `go/internal/chat/chat_elicitation_test.go` for the new Card UI interaction (`single_select` starts unselected, `Alt+1–9` / `Space` / click selects without submitting, `Confirm option N` / `Enter` confirms, `Decline` returns `ElicitationResponseDecline` when `OffersSkip()` is true, `Cancel` returns `ElicitationResponseCancel`, double-click does not submit) and regenerate `go/internal/chat/testdata/tests/golden/elicitation-dialog.txt` under `TZ=UTC`.
   - Update `go/internal/tui/priority_test.go` / `notifications_pane_test.go` with tests verifying:
     - Priority → Decisions renders `PERMISSION` / `QUESTION` badge headers and borderless unified card bodies with `Alt+1–9` + `Enter` / `Confirm option N` / `Decline`.
     - Priority → Decisions preserves compact 7-row inline answerability and scrollbar `scrollToEnd` stability.
     - Priority → Activity remains untouched (chaining, headers, prose cards, quick reply, buttons).
     - Update affected TUI golden(s) (e.g., `combined-dashboard-render.txt` where inline elicitation renders) under `TZ=UTC` and inspect the exact golden diff to confirm Activity and Decision Card goldens remain clean!
   - Run `gofmt`, `sumcheck`, `fmacheck`, `l10ncheck`, `TZ=UTC ./go/scripts/go-dev test -count=1 ./internal/chat/... ./internal/tui/...`, targeted CLI tests, `./go/scripts/go-dev build ./...`, and `./go/scripts/build.sh`.
   - Commit, run `request_review`, fix any findings, merge upstream if needed (re-checking compilation), and push Milestone 2 to `origin/master`.

---

### Milestone 3: Local Optimized Install & Verification

After both milestones are cleanly reviewed and pushed to `origin/master`:
1. Build and install all 7 optimized binaries into `/home/jonathan/.local/bin/` with `MJ_GO_OPTIMIZE=1` (and **never** `MJ_BUILD_CHANNEL=release`, never editing git/source while installing):
   - Native `mj`, `mj-worker`, `mj-voice-worker` (via `MJ_GO_OPTIMIZE=1 ./scripts/install.sh`)
   - Static Linux musl workers: `mj-worker-x86_64-unknown-linux-musl` and `mj-worker-aarch64-unknown-linux-musl`
   - Cross-compiled macOS workers: `mj-worker-aarch64-apple-darwin` and `mj-worker-x86_64-apple-darwin`
2. Verify every single one of the 7 binaries in `/home/jonathan/.local/bin/` with `go version -m`: confirm `vcs.revision` matches pushed `HEAD`, `vcs.modified=false`, and no dev `-gcflags` are present.

## Concrete Steps

All commands run from `/home/jonathan/Projects/mjolnir/.mj/clones/2b8b86079aba42b9f672c7629c9f364c`.

### Milestone 1 (Web)
1. Implement `ActionCard.tsx`, update `DecisionCardItem.tsx`, update `elicitationLogic.ts` and `ElicitationField.tsx`, replace `ElicitationSheet.tsx` with `ElicitationCard.tsx`, simplify `ElicitationHost.tsx` and `InlineElicitationCard.tsx`, update Web l10n catalogs and tests.
2. Validate Web:
   - `npm --prefix web run l10n`
   - `npm --prefix web run typecheck`
   - `npm --prefix web test`
   - `npm --prefix web run build`
3. Validate Go server tests & compile:
   - `./go/scripts/go-dev test -count=1 ./internal/server/...`
   - `./go/scripts/go-dev build ./...`
4. Audit `git diff` (confirm `NotificationItem.tsx` and Activity tab of `NotificationsView.tsx` are untouched), commit staged changes on `master`, call `request_review`, resolve any findings, merge `origin/master` if ahead (and recompile), push to `origin/master`.

### Milestone 2 (Go TUI & Chat)
1. Implement unified Card UI in `go/internal/chat/` and `addElicitationCard` in `go/internal/tui/`, leaving `addNotificationCard` for `PriorityTabActivity` untouched.
2. Update Go l10n catalogs (`source.json`, `es.json`, `fr.json`, `pt-BR.json`) and regenerate affected goldens under `TZ=UTC`.
3. Validate Go:
   - `(cd go/scripts/l10ncheck && go run . ../..)`
   - `TZ=UTC ./go/scripts/go-dev test -count=1 ./internal/chat/... ./internal/tui/...`
   - `./go/scripts/go-dev vet -vettool=/home/jonathan/.cache/mjolnir/build/mj-sumcheck ./internal/chat/... ./internal/tui/...`
   - `./go/scripts/go-dev build ./...`
   - `./go/scripts/build.sh`
   - Targeted CLI priority/wheel/pointer tests.
4. Audit `git diff` (confirm Activity layout/chaining/headers untouched), commit staged changes on `master`, call `request_review`, resolve any findings, merge `origin/master` if ahead (and recompile), push to `origin/master`.

### Milestone 3 (Install)
1. Run `MJ_GO_OPTIMIZE=1 ./scripts/install.sh` and build/install the 4 cross-platform `mj-worker-*` binaries into `/home/jonathan/.local/bin/`.
2. Run `go version -m` on all 7 binaries and verify `vcs.revision == git rev-parse HEAD` and `vcs.modified=false`.

## Validation and Acceptance

- **Web acceptance:**
  - `npm --prefix web run l10n`, `npm --prefix web run typecheck`, `npm --prefix web run build`, and `npm --prefix web test` all exit 0 with zero failing tests.
  - `./go/scripts/go-dev test -count=1 ./internal/server/...` exits 0.
  - Visual/DOM contract verified by automated tests: Permission and Question cards render with `ActionCardShell`, `Permission`/`Question` badge, numbered `ActionCardOption` buttons with `⌘1 / Ctrl+1`, unselected initial state, explicit `Confirm selection` button, `Decline` (disabled when `skip: false`), and `Cancel`; no `permissionBanner` and no `elicitation-dock` inside Priority → Decisions or desktop Conversation; phone Conversation shows the same inline card as desktop (no dock, modal or `Peek transcript`); `NotificationItem` and Activity tab remain unchanged.
- **Go TUI/chat acceptance:**
  - `(cd go/scripts/l10ncheck && go run . ../..)` exits 0.
  - `TZ=UTC ./go/scripts/go-dev test -count=1 ./internal/chat/... ./internal/tui/...` exits 0 with all updated goldens and new Card UI regressions passing.
  - `sumcheck` vet passes on `./internal/chat/... ./internal/tui/...`.
  - `./go/scripts/go-dev build ./...` and `./go/scripts/build.sh` exit 0.
  - Automated tests verify: in Conversation and Priority → Decisions, Permission and Question cards start unselected, select via `Alt+1–9` / `Space` / click without auto-submitting, never auto-submit on double-click or blank `Enter`, submit via `Confirm option N` / `Enter`, support `Decline` when `OffersSkip()` is true and `Cancel` / `Cancel turn`, render borderless inside Priority → Decisions with `PERMISSION`/`QUESTION` badge headers, preserve compact 7-row inline answerability and scrollbar bottom-pinning, and leave `PriorityTabActivity` untouched.
- **Review & Install acceptance:**
  - Clean `request_review` verdicts on both Milestone 1 and Milestone 2 before pushing to `origin/master`.
  - All 7 binaries in `/home/jonathan/.local/bin/` verified clean (`vcs.revision` matches pushed `HEAD`, `vcs.modified=false`).

## Idempotence and Recovery

- Both milestones are pure UI/presentation and client-side state refactors with zero database migrations, zero wire protocol changes, and full backward compatibility for persisted `ElicitationDraft` and `sessionStorage` drafts.
- If a worker hits an error or review requires adjustments, all edits remain local until committed and reviewed; `git diff` and `git checkout -- <file>` recover cleanly.
- If `origin/master` advances before push, fetch and merge `origin/master`, re-verify compilation (`./go/scripts/go-dev build ./...` and/or `npm --prefix web run build`), and push without rebasing.

## Artifacts and Notes

- Go reconnaissance report: `.mj/agents/b42ab1106ee60621ef2500eaa6fd1835/map.md`
- Web reconnaissance report: delivered by child `map-web-card-elicitation` and cross-checked directly against `DecisionCardItem.tsx`, `InlineElicitationCard.tsx`, `NotificationsView.tsx`, `ElicitationHost.tsx`, `ElicitationSheet.tsx`, `ElicitationDock.tsx`, `ElicitationField.tsx`, and `elicitationLogic.ts`.

## Interfaces and Dependencies

- **Web shared primitives (`web/src/components/ActionCard.tsx`):**
  - `CARD_BUTTON_CLASS: string`
  - `CARD_PRIMARY_BUTTON_CLASS: string`
  - `ActionCardShell({ active?, bounded?, className?, onKeyDown?, 'data-testid'?, 'aria-labelledby'?, children })`
  - `ActionCardBadge({ tone: 'accent' | 'warn' | 'muted', children })`
  - `ActionCardOption({ index, label, recommended?, description?, preview?, selected, multiple?, disabled?, showShortcut?, onSelect })`
- **Web unified elicitation card (`web/src/features/elicitation/ElicitationCard.tsx`):**
  - Replaces `ElicitationSheet.tsx`.
  - `ElicitationCardProps`: `{ session, request, pendingIndex, pendingTotal, variant: 'inline' | 'conversation', active?, autoFocus?, headerMeta?, footerExtra?, onSubmitted }`
- **Go `chat` exported surface (`go/internal/chat/chat_active_surfaces.go`):**
  - Existing `ActiveChat.DrawIn`, `ActiveChat.DrawElicitationIn`, `ActiveChat.ElicitationHeight`, `ActiveChat.SelectElicitationRequest`, `ActiveChat.HandleElicitationEvent` remain intact.
  - Add `ActiveChat.DrawElicitationCardIn(frame *Frame, area uv.Rectangle, focused bool) FrameSurfaces` and `ActiveChat.ElicitationCardHeight(width int) (int, bool)` for borderless Card rendering inside TUI Priority → Decisions, plus `ActiveChat.ElicitationIsToolPermission() bool` (or expose the active request's permission flag) so `addElicitationCard` displays the exact `PERMISSION` vs `QUESTION` badge.
