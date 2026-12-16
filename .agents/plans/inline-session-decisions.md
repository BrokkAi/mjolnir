# Answer open decisions in the session transcript

Maintain this living plan per `.agents/PLANS.md`.

## Purpose / Big Picture

A person reading a session can choose and confirm an answer there. Open cards appear inset with borders between transcript and input in Electron and the terminal. Priority keeps its editor and queue navigation. Mobile stays unchanged.

## Progress

- [x] (2026-12-16 04:11Z) Located the shared decision feed, renderers and transcript scroll owners.
- [x] (2026-12-16 04:13Z) Render and verify Electron cards.
- [x] (2026-12-16 04:19Z) Render and verify terminal cards.
- [x] (2026-12-16 10:31Z) Show a single terminal decision with explicit navigation, cover stopped transcripts and guard desktop Resume.

- [x] (2026-12-16) Keep the Electron decision pane mounted across history transitions.

## Surprises & Discoveries

The terminal's temporary rows after the transcript cannot be scrolled individually. A long card needs a position in the scroll calculations. Both clients already receive decisions muted in Priority.

## Decision Log

On 2026-12-16 Codex chose to show open cards for the current session regardless of notification muting, since muting controls Priority. Keep selection and submission state shared. Omit the redundant session link, Skip and Quick Reply. Never send hidden draft text. Use the existing decision response in history after the card closes.

On 2026-12-16 the user chose one decision at a time in the terminal. Pin the visible decision by ID so opening a long answer cannot change which decision Enter confirms. Reuse the Priority arrows and count. Left and Right also change cards.

On 2026-12-16 the user chose a stable, independently scrolling Electron pane. Keep the same card mounted as history loads so that focus and expanded answers survive.

## Context and Orientation

Priority is the inbox. Its terminal renderer is streamContext.addDecisionCard in go/internal/tui/priority_cards.go. It produces rows that paint and register clickable controls when visible. Electron uses the web inbox's DecisionCardItem component in web/src/features/notifications/DecisionCardItem.tsx. Both have the session ID and decision ID from the live feed.

## Plan of Work

In desktop/src/app/Conversation.tsx render DecisionCardItem in conversation mode alongside the transcript. Let the pane grow to half the available space above the composer and scroll independently. Verify shared response state and the absence of queue actions with the web tests.

Next use the space above the composer or elicitation (a blocking agent question) in go/internal/chat/chat_active_render.go. Supply the dashboard decision pane from go/internal/tui/combined.go through chat.ChatRegions. Use the existing question layout rule to size the pane. Paint only visible rows with the existing Priority renderer, and dispatch its controls in go/internal/tui/decision_cards.go with the clicked pane focused. Verify scrolling and a rendered fixture.

## Concrete Steps

Run from the repository root with Go, Node and the locked npm dependencies installed in desktop and web.

    npm --prefix desktop run typecheck
    npm --prefix web test -- decisions.test.tsx
    TZ=UTC go/scripts/go-dev test ./internal/chat ./internal/tui -run 'Decision|Golden|Transcript'

## Validation and Acceptance

Expect passing tests. Check that a card longer than the viewport scrolls within its pane, its options work, and the composer remains available. Priority should keep Quick Reply and Skip. Check removal and isolation across session switches.

## Idempotence and Recovery

These steps can run repeatedly. The changes only affect display and reuse existing actions. No migration or daemon install is required.

## Artifacts and Notes

Inspect the terminal golden (a saved complete frame) to check card placement and borders.

## Interfaces and Dependencies

Use the shared card and the existing session store on desktop. Pass a frame-local layout callback to chat in Go so chat can scroll arbitrary rows without importing the dashboard. Keep the existing daemon protocol.

## Outcomes & Retrospective

Electron typecheck and 18 decision tests passed, including a pending response shared across views. TestGoldenSessionDecisionPane verifies a scrolled confirmation, input focus, draft isolation and an agent question sharing the conversation. Review prompted two Electron fixes. Disclosures scroll independently and Resume uses the conversation return path.

Revised 2026-12-16 after user feedback to put terminal decisions between the transcript and input. This preserves the existing transcript scroll position.

Updated after keyboard review on 2026-12-16. Tab now visits the visible decision pane. Up, Down and page keys scroll the visible card. The existing decision shortcuts operate on that card. The golden also checks that Enter cannot confirm a replacement card before it is painted.

The single-card revision also uses the same pane in go/internal/tui/stopped_subagents.go. Desktop Resume goes through openSessionResume in desktop/src/app/sessionNavigation.ts to keep unsent files safe in both panes. The golden checks card navigation and changing feed order.

Updated after history-loading review on 2026-12-16. Render decisions from the independent session feed even while a transcript is opening or unavailable. Both kinds of stopped session now exercise the common terminal layout. A temporary React render check exercised missing, blocked, failed and loaded history plus the split-pane attachment guard.

On 2026-12-16 the user chose to give the terminal decision pane keyboard focus on click. The golden now starts with prompt focus and confirms a clicked option with Enter. In Electron, the existing conversation scroll observer also tracks viewport size. With 60 messages in Chromium, opening the pane previously hid the last 273 pixels. The transcript now stays at the end when following, and stays at position 100 when reading earlier messages. A common flexible transcript container keeps the pane above the input even during session detail errors.

On 2026-12-16 the user chose to reserve scrollbar space in the Electron transcript. At a window width of 690 pixels, a new scrollbar took 10 pixels from a streaming reply, causing a rewrap that hid the last 165 pixels. The desktop stylesheet reserves that width for the life of the transcript. This keeps viewport changes separate from message growth, which still pauses tall replies.
