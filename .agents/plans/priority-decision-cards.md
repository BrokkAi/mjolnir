# Text-only Decision Cards via mj-agents (Slice 1, #1889)


This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. Maintain this plan in accordance with `.agents/PLANS.md`.


## Purpose / Big Picture


When an engineer uses Mjolnir's composable hierarchy—top-level Lead sessions spawning orchestrators and worker sub-agents and absorbing routine sub-agent chatter—the remaining bottleneck is the boundary between a Lead and the human. Today, a Lead with several executive decisions ready for review must either dump all of them into one flat Markdown reply or block its entire turn on a text-only native question tool.

This plan delivers **Slice 1 (#1889)** of the Priority and Decision Cards effort for the Go Mjolnir cutover (`go/` and `web/`). After this change, top-level sessions and Leads can call non-blocking `propose_decision`, `append_decision_context`, and `withdraw_decision` MCP tools on `mj-agents` to publish typed, text-only **Decision Cards** carrying an immutable headline question, an opinionated recommendation, structured table and Markdown evidence blocks, 1 to 9 immutable consequence-labeled options, and pre-loaded collapsible context Q&A with citations. Because headline and options are immutable once created (and `append_decision_context` only appends supplemental evidence or Q&A), an option can never change meaning underneath the human; if the question or options change, the agent withdraws the old card and proposes a fresh one. Managed orchestrators and worker sub-agents never receive these tools and are rejected by the daemon via the store's parent relation, preserving Mjolnir's Lead-first hierarchy by construction.

Open Decision Cards are stored durably in the daemon's SQLite database, stay open cleanly across AFK (`operator_away`) transitions with truthful `MailboxEventBodyOperatorAway` notices, never depend on the GLiDE (`jev`) turn classifier, and appear in display order above the existing notification lists in the Go TUI `NotificationsPane` and Web `NotificationsView`. When the user picks an option, types an inline quick-reply note, or dismisses a card, the daemon delivers an unambiguous, trusted user-authority reply (`SenderUser`) into the session's durable mailbox so busy harnesses receive it at the next tool boundary (when mailbox hooks are configured) and idle sessions wake immediately—while idle workers with waiting cards remain quiet and safe to checkpoint, move, quota-swap, or upgrade.

Subsequent slices are tracked as separate GitHub issues and are explicitly out of scope for this plan: `#1890` (Slice 2: reviewhost-owned Round-3 check-in cards), `#1891` (Slice 3: Priority pane centerpiece in Go TUI and Web UI with unified daemon-owned feed ordering, prose-`?` deduplication follow-up, and split-grid retirement, coordinating with `#1806` and `#1818`), `#1892` (Slice 4: image artifacts, Web lightbox, and TUI half-block preview), `#1893` (deferred native question-tool suppression), and `#1894` (deferred TUI native pixel graphics).

To see Slice 1 working end-to-end after implementation, start an isolated Go Mjolnir instance (`go/bin/mj`), open the Go TUI and Web UI, and start a top-level session with a real harness (Claude Code or Codex). Have the session call `propose_decision` with a Markdown/table comparison, two consequence-labeled options, and a context Q&A item, optionally append late evidence via `append_decision_context`, and either continue working or go idle. Observe the card appear immediately above existing notifications in both the TUI `NotificationsPane` and Web `NotificationsView` (even with `MJ_JEV_DISABLED=1`), expand the `?1` Q&A inline, confirm option `1` (or submit an inline quick-reply note), and observe the real model receive the trusted `"Message from the user:"` mailbox event and act on the chosen option in both the mid-turn and post-idle cases without restarting the worker.


## Progress


- [x] (2026-12-08 20:05Z) Completed initial reconnaissance of `go/internal/` and `web/` across store, worker MCP, relay/mailbox, AFK, reviewhost, attention, HTTP server, Go TUI, and Web UI.
- [x] (2026-12-08 20:54Z) Authored initial combined ExecPlan and sent it to MJ Advisor (`96bacb9061fd1e1beaca8769328ffa98`) for review.
- [x] (2026-12-08 21:11Z) Received MJ Advisor's consolidated review across seven independent verifiers and obtained user sign-off on AFK simplification, 4-slice re-cut, deferrals, and Go-only post-cutover scope.
- [x] (2026-12-08 21:38Z) Filed GitHub tracking issues `#1889` (Slice 1, self-assigned and labeled `agent-in-progress`), `#1890` (Slice 2), `#1891` (Slice 3), `#1892` (Slice 4), `#1893` (deferred native suppression), and `#1894` (deferred pixel graphics).
- [x] (2026-12-08 21:48Z) Rewrote ExecPlan for Slice 1 (`#1889`) and received MJ Advisor's re-check (6 required edits + smaller polish items).
- [x] (2026-12-08 21:58Z) Applied MJ Advisor's re-check fixes and two user-directed improvements (extend `MailboxEventBodyOperatorAway` with `OpenCards` instead of untrusted `PlainText`; make card headline/options immutable with append-only `append_decision_context`), updated `#1891`, and returned those two adjustments to MJ Advisor.
- [x] (2026-12-08 22:02Z) Received MJ Advisor final sign-off ("No further round needed") and folded in the final two fixes (keep `request` required without `omitempty` + dual constructors + explicit transcript behavior; replace `last_append_request_id` with `decision_card_appends(decision_id, request_id)` for order-independent append idempotence).
- [x] (2026-12-08 22:06Z) Merged latest `origin/master` (`b9eb5b0c0`) and verified schema `189` and relay protocol `112` remain the next free numbers.
- [x] (2026-12-08 22:32Z) Milestone 1: Go SQLite schema 189 (breaking), `core/decision.go`, extended `MailboxEventBodyOperatorAway` (protocol 112), store CRUD with derived visibility, `decision_card_appends`, `EnqueueMailboxEventWith` admission, and trusted `SenderUser` delivery. Full `./internal/core` and `./internal/store` packages, `gofmt`, `fmacheck`, and `vet` passed.
- [x] (2026-12-08 22:51Z) Milestone 2: `propose_decision`, `append_decision_context`, and `withdraw_decision` MCP tools on `mj-agents` (`readOnlyHint: true`, top-level roles only), durable daemon dispatch + upgrade-admitted `RespondDecision`, standing instructions + golden updates, `< 112` `prepareReviewOrReport` regression, and full `go-dev build ./...` + `workermcp`/targeted `worker`/`workerstaging`/`daemon` tests passed.
- [x] (2026-12-08 23:11Z) Milestone 3: Independent sorted `DecisionCards` publication in `RuntimeMetadata`, `daemonfeed`, `ViewerSnapshot`, and SSE deltas (never forcing `SessionAttentionNeedsInput`), `store/web_push.go:CardEntries` dedupe (`"decision:" + decision_id`), synchronous `respond-decision` action and `POST /api/v1/sessions/{id}/decisions/{did}/respond` route, and `HttpDaemonClient.RespondDecision`. All `client`, `store`, `daemon`, `server` checks, `gofmt`, `fmacheck`, `vet`, and `go-dev build ./...` passed.
- [x] (2026-12-08 23:44Z) Milestone 4: Rendered Decision Cards above unchanged notifications in Go TUI `NotificationsPane` (`37/37` `TZ=UTC` goldens incl. new `decision-cards.txt`, full `tui` + `cli` suites) and React Web `NotificationsView` (`258` Vitest tests, `typecheck`, `vite build`, `go/scripts/sync-assets.sh`, `7/7` `tests/e2e/web` unit, `30/30` Playwright deterministic, `fmacheck`, `go-dev vet ./internal/...`, and `./go/scripts/build.sh` passed).
- [x] (2026-12-09 05:54Z) Isolated real-harness end-to-end verification passed against `./go/bin/mj` + `./go/bin/mj-worker` with Claude Opus 5.5 on both post-idle wake (`#1761`) and mid-turn + `append_decision_context` delivery; isolated instance and `/tmp/mj-decisions-e2e` cleaned up.
- [x] (2026-12-09 06:08Z) Before-push Review Round 1: overrode two out-of-scope findings (Round-3 reviewhost cards `#1890`; Priority primary view `#1891`) and fixed all four legitimate findings (`Alt+1`–`Alt+9` / `Alt+q 1–9` shortcuts so quick-reply typing never triggers option selection; single durable `AlertEvent` terminal alert path; `append_seq` commit ordering on `decision_card_appends`; unique append-stable Q&A IDs in store + disjoint `id:`/`idx:` client keys).
- [x] (2026-12-09 06:26Z) Before-push Review Round 2: fixed both P2 findings (reconcile AFK away/back card notices via `core.ApplyRow` pruning, `proposed_away_period`, and `MailboxEventBodyOperatorBack{OpenCards}`; wrap or stack TUI evidence tables losslessly in narrow terminals).
- [x] (2026-12-09 12:45Z) Before-push Review Round 3 check-in (approved by Jonathan): simplified AFK card return notices to one dedicated `operator-back-cards-*` path (strict one-of `MailboxEventBodyOperatorBack` so re-away prunes 100% of undelivered card return notices), moved `DecisionCards` out of `RuntimeMetadata`/`ViewerSnapshot` wire JSON onto `RuntimeProjection` (`json:"-"`), added cursor-pinned NDJSON catch-up (`/api/v1/decision-cards/stream`), incremental `RuntimeDelta.DecisionCards` `KeyChanges` with `MaxFrameBytes/2` burst reset fallback, and per-card Web SSE streaming (`decision_cards_reset`/`decision_card`/`decision_cards_synced`/`decision_card_removed`) so only a single card ever needs to fit under 8 MiB.
- [x] (2026-12-09 13:09Z) Before-push Review Round 4: overrode Reviewer 2's 64 KiB cap finding (intentional Slice 1 text-card ceiling) and fixed all four Reviewer 1 findings (share unchanged `*core.DecisionCard` entries across retained runtime snapshots + skip SQLite reload via `store.DecisionCardsRevision()` when unchanged; stream browser SSE catch-up frames one-by-one as encoded; batch Web catch-up in a `Map` publishing once at `decision_cards_synced`; track `PublishedAlertSequence` on `RuntimeReplica` so concurrent `loadSessionTail` cursor expiration never drops unpublished alerts).
- [ ] Pass final before-push `request_review` and push to `origin/master`.


## Surprises & Discoveries


- Observation: Go's current SQLite schema revision is `188`, not `185`. While `baselineSchemaVersion = 185` in `go/internal/store/database_schema.go:769-777`, `go/internal/store/database.go:36-40` already reserves `186` (`closeKindRevision`), `187` (`windowsSSHTargetRevision`), and `188` (`githubQueryRevision`), and the forward ladder at `database_schema.go:5420-5489` applies those three migrations on top of the `185` baseline. Also note `origin/master` moved past `cc0293820` in `database_schema.go`, so implementation must merge `origin/master` first while targeting `189`.
  Evidence: `go/internal/store/database.go:36-40` and `go/internal/store/database_schema.go:1711-1740,5420-5505`.

- Observation: `MailboxEventBodySessionMessage` with `From.Type == SenderUser` (`core/mailbox.go:740-742,1069-1105`) renders outside `<untrusted-mailbox-events>` as `"Message from the user:"` with `trusted = true` and no "another agent session" trailer on all active workers, and already receives active-move holding (`daemon/daemon_mailbox_delivery.go:558`) and closed-recipient refusal (`daemon/daemon_mailbox_delivery.go:644-648`). Furthermore, `store.EnqueueMailboxEventWith` (`store/database_mailbox.go:438-480`) already reads `recipientDispositionWith` inside the same transaction and refuses session messages for `Closing`, `Stopped` (with `"resume it before sending a message"`), `Destroying`, `DestroyedWithDataLoss`, `Lost`, `Error`, and `StartupCleanup` except during an active move.
  Evidence: `go/internal/core/mailbox.go:165-171,740-742,1069-1105`, `go/internal/store/database_mailbox.go:438-480`, and `go/internal/daemon/daemon_mailbox_delivery.go:557-570,640-650`.

- Observation: `MailboxEventBodyOperatorAway` (`core/mailbox.go:284-286,563-567,746-753,814-824`) is decoded strictly (`transcriptStrictDecode`, denying unknown fields) and currently hardcodes blocking-form refusal wording (`"Mjolnir answered this request for them... make the same request again"`). Sending an untrusted `PlainText` event for open-card AFK notices would wrap a daemon-authored operator-presence notice inside `<untrusted-mailbox-events>` as `"External event:"`, whereas extending `MailboxEventBodyOperatorAway` with an optional `OpenCards []string` field gated by a conditional `MinimumRelayProtocol()` bump (`RelayOperatorAwayOpenCardsProtocol = 112`, matching `MailboxEventBodySubagentFinished` at `:412-424`) keeps operator-presence notices on one trusted daemon API.
  Evidence: `go/internal/core/mailbox.go:284-286,412-435,563-567,746-753,814-824,1085-1097`.

- Observation: `mj-agents` is not mounted on every top-level launch. Shared Claude homes explicitly skip `mj-agents` registration (`go/internal/worker/acp_launch.go:175-178,537-547`) and omit its standing instructions (`go/internal/worker/acp_instructions.go:51`). Authoritative sub-agent identity lives in the daemon store's parent relation (`store.LoadSubagent`), not launch role capabilities (`core/worker_launch.go:1041-1057`).
  Evidence: `go/internal/worker/acp_launch.go:175-178,537-547` and `go/internal/core/worker_launch.go:1041-1057`.

- Observation: Claude Code's Plan mode prompts for user approval on every MCP tool lacking `readOnlyHint: true`, even when listed in `allowedTools`. `workermcp/subagent_mcp.go:1220-1244` already wraps `handbackTool()` in `readOnly(...)` for this exact reason.
  Evidence: `go/internal/workermcp/subagent_mcp.go:1220-1244`.

- Observation: `store/web_push.go:484-535` (`CardEntries`) already projects pushable items into a `map[string]PushEntry` keyed by stable item identity and filters `NotificationsIgnored`, so emitting `"decision:" + card.DecisionID` directly from `CardEntries` reuses the existing web-push deduplication owner with no new table or cache.
  Evidence: `go/internal/store/web_push.go:472-535`.

- Observation: Forcing `SessionAttentionNeedsInput` inside `daemon_attention.go:projectStates` would fabricate empty legacy notification cards, mask `failed`/`unreachable`, and trigger stale `question_message` locator fetches (`cli/session_presentation.go:38-49`). Publishing sorted `DecisionCards` independently and rendering them above the existing notification list avoids both those bugs and unnecessary golden/Playwright churn from reordering existing notifications before `#1891`.
  Evidence: `go/internal/daemon/daemon_attention.go:679-780,975-1040` and `go/internal/cli/session_presentation.go:38-49`.

- Observation: Today's TUI `NotificationsPane` sits above the conversation (`go/internal/tui/combined.go:5-8`), the default prefix key is `ctrl+b` (`go/internal/core/config_keys.go:30`), `prefix+p` is `PreviousWorkspace` (`go/internal/tui/actions.go:1705`), and the existing `NotificationsPane` quick reply calls `DashboardActionNotificationReply` -> `submitHumanPrompt`, which would leave a Decision Card open and clear unrelated Round-3 review gates if reused for card replies.
  Evidence: `go/internal/tui/combined.go:5-8`, `go/internal/tui/notifications_pane.go:1181-1216`, and `go/internal/daemon/daemon_state.go:1551-1571`.


## Decision Log


- Decision: Re-cut the original multi-feature plan into four independently shippable Go-only slices (`#1889`, `#1890`, `#1891`, `#1892`) plus two deferred follow-ups (`#1893`, `#1894`), and scope this ExecPlan strictly to Slice 1 (`#1889`: text-only Decision Cards rendered above existing notifications).
  Rationale: Proves real-harness end-to-end behavior (including `#1761` post-idle wake reception) on a compact footprint before layering reviewhost cards (`#1890`), Priority layout + unified daemon feed ordering (`#1891`), and images (`#1892`). Jonathan approved the re-cut and confirmed Go-only scope because the Go cutover is here and Rust will be removed soon.
  Date/Author: 2026-12-08, Jonathan Ellis, MJ Advisor, & parent.

- Decision: Make Decision Card `headline`, `recommendation`, `summary`, and `options` immutable after creation (`propose_decision` is create-only), and provide `append_decision_context(decision_id, evidence?, context_qa?)` storing each append as its own row in `decision_card_appends(decision_id, request_id)` (`INSERT ... ON CONFLICT DO NOTHING`). If the question or options change, the agent calls `withdraw_decision` and proposes a new card.
  Rationale: Jonathan pointed out that append-only context with immutable options is structurally better than full-replace mutation guarded by an `updated_at_ms` conflict token: an option can never change meaning underneath a human click, and withdrawing/re-proposing mints a new `decision_id` so stale clicks naturally fail with 409. MJ Advisor further showed that a single `last_append_request_id` column fails when parallel appends A1 and A2 reorder across a crash; storing one row per `(decision_id, request_id)` makes append idempotent in any order, eliminates read-modify-write mutation of `decision_cards`, and lets the transaction bound the full materialized card (base proposal plus all appends) against `core.MaxElicitationBytes`.
  Date/Author: 2026-12-08, Jonathan Ellis, MJ Advisor, & parent.

- Decision: Extend `MailboxEventBodyOperatorAway` with `OpenCards []string` (`json:"open_cards,omitempty"`) while keeping `Request string` required (`json:"request"`, no `omitempty`), enforce the "exactly one of `Request` or `OpenCards`" invariant via two constructors (`NewOperatorAwayForm` and `NewOperatorAwayOpenCards`), gate `OpenCards` behind conditional `MinimumRelayProtocol()` returning the next free protocol number (`RelayOperatorAwayOpenCardsProtocol = 112` today, staying `45` for existing form refusals), and keep `transcript/projection_observation.go:1240` skipping `OperatorAway` events intentionally (quiet transcript, matching form-away notices).
  Rationale: Jonathan pushed back on using `PlainText` (which wraps non-`review`/`project-tools` events in `<untrusted-mailbox-events>` as `"External event:"`) when `MailboxEventBodyOperatorAway` already exists as Mjolnir's trusted daemon-authored operator-presence event. Keeping `request` without `omitempty` guarantees form-refusal JSON stays byte-identical for `< 112` workers even if `request` is empty, while `112+` card notices carry `"request":""` alongside `"open_cards"`. `prepareReviewOrReport` already degrades `< 112` workers automatically with no extra branch. Explicitly noting `Wake: true` on `setWith` starts a turn in any idle top-level session with open cards on each away transition (including auto-AFK), matching today's away-refused pending forms.
  Date/Author: 2026-12-08, Jonathan Ellis, MJ Advisor, & parent.

- Decision: Keep every Decision Card `open` while away; return `operator_away: true` in `propose_decision` when proposed while away; and have `store/database_operator_away.go:setWith` enqueue one extended `MailboxEventBodyOperatorAway{OpenCards: ...}` per active top-level session with open cards on `false -> true` transitions. Answering while away leaves `operator_away` unchanged (matching `submitHumanPrompt`), and worker-side ACP presence propagation remains eventual.
  Rationale: Cards do not block the harness, so refuse-once (`afk_deferred`, `topic_key`, repeat-hold, `OperatorBack` folding) adds state-machine complexity without value. Keeping cards `open` lets the agent decide whether to proceed on a safe reversible default (and withdraw the card) or continue disjoint work, while leaving every unresolved card visible on return.
  Date/Author: 2026-12-08, Jonathan Ellis, MJ Advisor, & parent.

- Decision: Store Decision Cards in Go's SQLite database at breaking schema revision `189` (`minimum_compatible_version = 189`, because `mailbox_outbox` can hold `operator_away` rows carrying `open_cards` that an older strict decoder on `188` would reject), put fixed/small columns ahead of large `TEXT` payload columns per `AGENTS.md`, use `REFERENCES sessions(session_id) ON DELETE CASCADE` plus destroy-trigger cleanup, keep three statuses (`open`, `answered`, `withdrawn`), drop redundant `withdrawn_request_id` (withdraw is idempotent by state), and use one partial index on `(session_id, created_at_ms DESC) WHERE status = 'open'`.
  Rationale: Matches Go's schema ladder (after `188`), `AGENTS.md` table-column layout rules, and strict outbox compatibility honesty without speculative indexes or redundant columns.
  Date/Author: 2026-12-08, MJ Advisor & parent.

- Decision: Derive card visibility in `LoadOpenDecisionCards` by joining `sessions` (hiding `Closing`, `Destroying`, `DestroyedWithDataLoss`, `Lost`, `Error`, `StartupCleanup`, and archived sessions; keeping `Stopped` visible as `"Suspended — resume to answer"`) instead of sprinkling `WithdrawOpenDecisionCardsTx` hooks across lifecycle transitions, and rely directly on `store.EnqueueMailboxEventWith`'s own `recipientDispositionWith` admission inside `RespondDecision` (rolling back the answer and returning HTTP 409 on `RefusalPrecondition`) instead of writing a second session-disposition predicate.
  Rationale: One owner per fact eliminates duplicated disposition logic and preserves cards cleanly if a session recovers from `Error` or `Lost`. `EnqueueMailboxEventWith` already refuses `Stopped` with `"resume it before sending a message"` and handles active-move holds atomically. Drop the redundant "runnable" check in `ProposeDecision` too—only session existence and the store parent-relation check (`store.LoadSubagent`) belong there.
  Date/Author: 2026-12-08, MJ Advisor & parent.

- Decision: Deliver human Decision Card responses as `core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderUser}, Text: ...}` with `Wake: true` and `event_key = "decision-response:" + decision_id`, strictly separating the human's decision/note from quoted agent-authored card context. Treat inline Quick Reply as `RespondDecision(kind="note")`, treat `dismiss` as `RespondDecision(kind="dismiss")` mailing `"dismissed by the user — proceed on your own judgment"`, drop `command_id` in favor of CAS on `open -> answered` (matching payload idempotent, mismatch 409), acquire a labeled upgrade admission (`"decision card response"`) on the respond write, and call `NotifyMailboxOutboxChanged()` after commit.
  Rationale: Reuses the existing trusted user-authority wire shape with active-move hold and closed-session refusal, prevents agent-written option prose from spoofing user instructions, avoids silent agent stranding on dismiss, and prevents card quick replies from accidentally invoking `submitHumanPrompt`.
  Date/Author: 2026-12-08, MJ Advisor & parent.

- Decision: Bound each card's total serialized size to `core.MaxElicitationBytes` (`64 KiB`, `core/elicitation.go:41`, checked on both `propose_decision` and `append_decision_context`), publish sorted `DecisionCards` as their own independent fact on `RuntimeMetadata` and `ViewerSnapshot` without forcing `SessionAttentionNeedsInput`, render them above the existing TUI and Web notification lists (deferring unified `PriorityOrder`/`PriorityBand` reordering to `#1891`), reuse `store/web_push.go:CardEntries` for web-push dedupe, and verify `propose_decision` / `append_decision_context` / `withdraw_decision` with `readOnlyHint: true` on the pinned Claude bridge (matching `handbackTool()`).
  Rationale: Reusing `MaxElicitationBytes` bounds SSE/snapshot fan-out against `MaxFrameBytes` using an existing documented limit rather than a speculative guess. Deferring unified reordering to `#1891` avoids churning existing TUI goldens and Playwright notification order expectations in Slice 1.
  Date/Author: 2026-12-08, MJ Advisor & parent.


## Outcomes & Retrospective


Slice 1 (`#1889`) is implemented across `go/` and `web/` on `master`:
- **Core & Store (schema `189`, breaking; relay protocol `112`):** Immutable-option text-only Decision Cards (`decision_cards`) with transaction-ordered `decision_card_appends(decision_id, request_id)` (`append_seq` + `UNIQUE(decision_id, append_seq)`), unique append-stable Q&A IDs assigned/validated at write time, derived open-card visibility joining `sessions`, single-owner recipient admission via `store.EnqueueMailboxEventWith`, trusted `SenderUser` response mailbox delivery, and extended `MailboxEventBodyOperatorAway{OpenCards}` AFK notices.
- **MCP & Daemon:** Top-level-only `propose_decision`, `append_decision_context`, and `withdraw_decision` tools on `mj-agents` (`readOnlyHint: true`), durable delegation dispatch, labeled upgrade admission (`"decision card response"`), standing instructions + golden update, and `< 112` plain-text fallback coverage.
- **Projection, API, Alerts, and UIs:** Independent sorted `DecisionCards` flow through `RuntimeMetadata`, `daemonfeed`, `ViewerSnapshot`, SSE deltas, and `store/web_push.go:CardEntries` (`"decision:" + decision_id` durable alert/push identity) without forcing `SessionAttentionNeedsInput`. Go TUI `NotificationsPane` (`Alt+1`–`Alt+9` option highlight, `Alt+q` + digit context toggle, isolated quick-reply drafts, durable `AlertEvent` terminal notifications) and React Web `NotificationsView` render Decision Cards above unchanged existing notifications.
- **Validation & Gaps:** Unit/integration suites across `core`, `store`, `workermcp`, `worker`, `workerstaging`, `client`, `daemon`, `server`, `tui` (`37/37` `TZ=UTC` goldens), `cli`, `web` (`261` Vitest), `tests/e2e/web` (`7` unit + `30` deterministic Playwright), and isolated real-harness Claude Code E2E (post-idle `#1761` wake and mid-turn + `append_decision_context`) passed. Remaining real-harness limitation: Claude Plan mode interactive permission prompts were not separately enabled during the isolated headless run (covered statically by `readOnlyHint: true` matching `handbackTool()`). Follow-ups remain tracked in `#1890`–`#1894`.


## Context and Orientation


This repository is completing its cutover from the legacy Rust workspace (`mj-*`) to the Go implementation under `go/` (`module github.com/BrokkAi/mjolnir/go`, Go 1.27.4), sharing the React 19 / TypeScript / Vite web viewer under `web/`. All backend, worker, store, server, and TUI edits in this plan target **`go/`** and **`web/`** only. Intentional Go-only divergences from Rust carry a brief explanatory comment and commit-body note per `.agents/docs/go-port/replay-brief.md:136-143`. Before writing code, fetch and merge `origin/master` because `go/internal/store/database_schema.go` and other Go files advanced past `cc0293820` (`189` remains the next free schema revision).

The **daemon** (`go/internal/daemon/`, `go/internal/controller/`, `go/internal/server/`, `go/internal/store/`) is the control-plane process (`mj daemon-run`) owning SQLite, session lifecycle, attention/feed projection, HTTP/SSE serving, and mailbox delivery. SQLite schema state lives in `go/internal/store/database.go` (`schemaVersion = 188`, `githubQueryRevision = 188`) and `go/internal/store/database_schema.go` (fresh stores load `go/internal/store/data/database/baseline.sql` at `185` and run forward migrations `186`–`188`, verifying the ledger matches `schemaVersion`). All database writes serialize through the daemon's writer (`go/internal/store/database_writer.go`).

A **worker** (`go/internal/worker/`, `go/internal/workerbin/`) runs per session on localhost, inside a container, or over SSH/EC2. It drives the native harness over ACP (`go/internal/worker/acp_drive.go`, `acp_launch.go`), owns the relay journal (`go/internal/core/relay.go`, currently `RelayProtocolVersion = 111`, `RelayStateVersion = 36`), and exposes local Unix sockets for MCP tool bridges (`go/internal/workermcp/`).

The **`mj-agents` MCP server** (`go/internal/workermcp/subagent_mcp.go`, role tool lists in `go/internal/core/subagent.go:1672`) runs as a stdio child (`hel worker subagent-mcp`) and sends `core.SubagentToolRequest` messages over `<worker_root>/subagents.sock` to `SubagentEndpoint` (`go/internal/worker/worker_runtime_subagents.go:2014`). The daemon claims queued requests and runs `executeSubagentToolDurableWithPeer` (`go/internal/daemon/server_runtime_api.go:1130-1205`), which loads and stores `StoredDelegationResult` by `(parent, request_id)`. Shared Claude homes skip `mj-agents` registration (`go/internal/worker/acp_launch.go:175-178,537-547`) and omit its standing instructions (`go/internal/worker/acp_instructions.go:51`). Standing instructions live in `go/internal/core/session_instructions.go` with goldens under `go/internal/worker/testdata/tests/golden/` and `go/internal/workerstaging/testdata/tests/golden/`.

The **durable mailbox** (`go/internal/core/mailbox.go`, `go/internal/store/database_mailbox.go`, `go/internal/daemon/daemon_mailbox_delivery.go`) delivers events from `mailbox_outbox` (primary key `event_key` with `SameIdentity` checks). `store.EnqueueMailboxEventWith` (`store/database_mailbox.go:438-480`) validates recipient disposition (`recipientDispositionWith`) inside the caller's transaction, refusing `Closing`, `Stopped` (returning `"resume it before sending a message"`), `Destroying`, `DestroyedWithDataLoss`, `Lost`, `Error`, and `StartupCleanup` except during active moves. `MailboxEventBodySessionMessage` with `From: Sender{Type: SenderUser}` (`core/mailbox.go:740-742,1069-1105`) renders outside `<untrusted-mailbox-events>` as `"Message from the user:"` with `trusted = true` on all active workers, receives active-move holding (`daemon_mailbox_delivery.go:558`), and refuses closed recipients (`daemon_mailbox_delivery.go:644-648`). Busy workers with active mailbox hooks drain at the next tool boundary (`go/internal/worker/mailbox_hook.go`); other busy launches queue until turn end; idle live workers wake when `Wake: true`. Calling `NotifyMailboxOutboxChanged()` wakes the delivery loop immediately after commit.

**AFK mode (`operator_away`)** is stored in `operator_away`, `operator_away_requests`, and `operator_away_workers` (`go/internal/store/database_operator_away.go`) and mutated atomically in `setWith` (`:133`). Worker-side ACP refusal state (`go/internal/worker/acp_operator_away.go`) syncs asynchronously via `SyncNow` and reconnect.

**Attention and projection** are owned by `go/internal/daemon/daemon_attention.go` (`update`, `projectStates`), published into `client.RuntimeProjection` (`go/internal/client/runtime_feed.go`), consumed by the Go TUI (`go/internal/tui/notifications_pane.go`, rendered above the conversation in `go/internal/tui/combined.go:5-8`), projected into `server.ViewerSnapshot` (`go/internal/daemon/server_runtime_publication.go`, `go/internal/server/server_viewer_types.go`, `server_viewer_wire.go`, `server_viewer_feed.go` SSE `/api/v1/viewer/events`), and rendered in `web/src/features/notifications/` (`NotificationsView.tsx`, `NotificationItem.tsx`, `notificationsLogic.ts`). Desktop/bell alerts run in `go/internal/cli/dashboard_surface.go:231-254`, and web push deduplication lives in `go/internal/store/web_push.go:484-535` (`CardEntries`). `web/vite.config.ts` builds into `mj-server/src/web/dist`; `go/scripts/sync-assets.sh` copies that into `go/internal/server/data/web/dist` embedded by `go/internal/server/server_assets.go`.

Run Go compile checks and tests with `go/scripts/go-dev test ./internal/...`, build runnable `go/bin/mj` and `go/bin/mj-worker` binaries with `go/scripts/build.sh`, and run timestamp-sensitive TUI/chat goldens with `TZ=UTC`.


## Plan of Work


The work proceeds in four incremental, independently verifiable milestones after merging `origin/master`.


### Milestone 1: Schema 189, core Decision Card types, extended `OperatorAway`, store CRUD with derived visibility, and `SenderUser` delivery


At the end of this milestone, Go's SQLite store persists immutable-option text-only Decision Cards with append-only context, derives live visibility by joining `sessions`, uses `EnqueueMailboxEventWith` as the single recipient-disposition admission owner, integrates with AFK via extended `MailboxEventBodyOperatorAway`, and delivers trusted `SenderUser` mailbox replies.

First, create `go/internal/core/decision.go` defining `DecisionCardStatus` (`open`, `answered`, `withdrawn`), `DecisionResponseKind` (`option`, `note`, `dismiss`), `DecisionOption` (`ID`, `Label`, `Consequence`, `Recommended`), `DecisionQA` (`ID`, `Question`, `Answer`, `Citation`), `DecisionEvidenceBlock` (`//sumtype:decl` with `DecisionEvidenceTable` and `DecisionEvidenceMarkdown`), `DecisionCard` (`DecisionID`, `SessionID`, `Status`, `CreatedAtMs`, `UpdatedAtMs`, `ResolvedAtMs`, `ResponseKind`, `ChosenOptionID`, `ResponseNote`, `Headline`, `Recommendation`, `Summary`, `Options`, `Evidence`, `ContextQA`), and validation helpers. Enforce non-empty `Headline`, `1` to `9` options (matching keyboard digit keys `1`–`9`) with unique non-empty slug IDs and non-empty labels, valid table shapes (non-empty headers, matching row widths), non-empty Q&A questions and answers, and a combined serialized payload ceiling of `core.MaxElicitationBytes` (`64 KiB`, `core/elicitation.go:41`) enforced on both creation and every append so snapshot and SSE delta frames stay strictly bounded.

Second, implement trusted user-authority formatting in `go/internal/core/decision.go` and update `go/internal/core/mailbox.go`: update the comment on `SenderUser` (`core/mailbox.go:167-170`) to record its use for human Decision Card answers, and define `FormatDecisionResponseMailboxText(card, kind, optionID, note)` placing the human's selected option ID and/or user note (or dismiss instruction `"dismissed by the user without selecting an option. Proceed on your own judgment."`) first as explicit user instructions, strictly separated from a delimited, escaped `Quoted card context (agent-authored, for reference only)` block carrying the card headline and option text. Build outgoing events as `MailboxEvent{Key: "decision-response:" + card.DecisionID, Source: "decision", Wake: true, CreatedAtMs: resolvedAtMs, Body: MailboxEventBodySessionMessage{From: Sender{Type: SenderUser}, Text: text}}`.

Third, extend `MailboxEventBodyOperatorAway` in `go/internal/core/mailbox.go` and `go/internal/core/relay.go`. Add `RelayOperatorAwayOpenCardsProtocol` using the next free protocol number after merging `origin/master` (`112` today) and advance `RelayProtocolVersion` accordingly in `go/internal/core/relay.go` (no `RelayStateVersion` bump; relay snapshots stay at `36`). Add `OpenCards []string` (`json:"open_cards,omitempty"`) to `MailboxEventBodyOperatorAway` (`core/mailbox.go:284`) while **keeping `Request string` required (`json:"request"`, no `omitempty`)** so form-refusal JSON remains byte-identical for `< 112` workers even when `Request` is empty. Provide two explicit constructors—`NewOperatorAwayForm(request string)` and `NewOperatorAwayOpenCards(openCards []string)`—enforcing the invariant that exactly one of `Request` or `OpenCards` carries content (card notices carry `"request":""` alongside `"open_cards":[...]`, which only `112+` workers see). Keep `MinimumRelayProtocol()` returning `RelayOperatorAwayProtocol` (`45`) when `len(b.OpenCards) == 0` and returning `RelayOperatorAwayOpenCardsProtocol` when `len(b.OpenCards) > 0` (`prepareReviewOrReport` already degrades `< 112` workers cleanly without any new branch). In `DescribeMailboxEvent` (`core/mailbox.go:814-824`), branch explicitly on `len(b.OpenCards) > 0`: render `"Mjolnir: the operator is away"` (trusted via `mailboxIsOperatorEvent`, outside `<untrusted-mailbox-events>`) with accurate open-card wording and a dedicated `transcriptLine` (`"Told the agent you are away (open decision cards)"`), leaving `transcript/projection_observation.go:1240` skipping `OperatorAway` events intentionally (quiet transcript, matching form-away notices).

Fourth, advance Go's SQLite schema from `188` to the next free revision after merging `origin/master` (`189` today) in `go/internal/store/database.go` and `go/internal/store/database_schema.go` (breaking migration `189`, advancing `minimum_compatible_version` to `189` because `mailbox_outbox` can hold `operator_away` rows carrying `open_cards` that an `188` strict decoder would reject). Create two tables with fixed/small columns placed ahead of large `TEXT` payload columns per `AGENTS.md`: `decision_cards` (`session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE`, with one partial index `idx_decision_cards_open_session ON decision_cards(session_id, created_at_ms DESC) WHERE status = 'open'`) and `decision_card_appends` (`PRIMARY KEY (decision_id, request_id)`, cascading from both `decision_cards(decision_id)` and `sessions(session_id)`), and add cleanup for both tables in the `destroyed_with_data_loss` trigger (`database_schema.go:5480-5487`).

Fifth, create `go/internal/store/database_decisions.go` running every operation inside the daemon's serialized database writer (`database_writer.go`) in a single `BEGIN IMMEDIATE` transaction:

- `ProposeDecision(input)`: verifies the session row exists and is not a managed sub-agent (`loadSubagentTx` returns none; no duplicated session-disposition predicate). Derives `decision_id = "dec_" + input.RequestID`. If a row with `decision_id` already exists (crash replay before `StoreDelegationResult`), verifies `row.session_id == input.SessionID` (returning an error on cross-session mismatch) and returns the materialized card plus current `operator_away.away` idempotently. Otherwise inserts the immutable card with `status = 'open'`, reads `operator_away.away` in the same transaction, and returns `{Card, OperatorAway}`.
- `AppendDecisionContext(input)`: loads the card owned by `input.SessionID` together with all existing rows from `decision_card_appends` ordered by `(created_at_ms ASC, request_id ASC)`. If `(input.DecisionID, input.RequestID)` already exists in `decision_card_appends` (idempotent replay in any order, even across parallel appends reordered by a crash), returns the materialized card without re-inserting. If `status != 'open'`, returns `DecisionAlreadyResolvedError` carrying the resolution. Otherwise validates that the **entire materialized card** (base proposal plus all prior appends plus this append) stays within `core.MaxElicitationBytes`, inserts the append row with `INSERT INTO decision_card_appends (...) ON CONFLICT(decision_id, request_id) DO NOTHING`, and returns the materialized card without mutating the `decision_cards` row (`updated_at_ms` of the materialized card reflects `max(card.created_at_ms, max_append.created_at_ms)`).
- `WithdrawDecision(sessionID, decisionID)`: loads the card owned by `sessionID`. If `status == 'withdrawn'`, returns `{Status: "withdrawn", Card}` idempotently (no `withdrawn_request_id` column needed). If `status == 'answered'`, refuses withdrawal and returns `{Status: "already_answered", Card}` so the agent sees the user's answer. If `status == 'open'`, updates `status = 'withdrawn'` and `resolved_at_ms = now`.
- `RespondDecision(input)`: loads the materialized card owned by `input.SessionID`. If `status == 'answered'` and `(response_kind, chosen_option_id, response_note)` match identically, returns `{Card, Duplicate: true}` without re-inserting into `mailbox_outbox`. If `status == 'answered'` with any mismatch or `status == 'withdrawn'`, returns `DecisionConflictError` (HTTP 409). If `status == 'open'`, validates `kind` (`option` requires a valid `option_id` from the card; `note` requires empty `option_id` and non-empty trimmed `note`; `dismiss` requires empty `option_id` and empty `note`), updates `status = 'answered'`, `response_kind`, `chosen_option_id`, `response_note`, `resolved_at_ms`, and calls `enqueueMailboxEventWith` inside the **same transaction** with `event_key = "decision-response:" + decision_id`, `Wake: true`, and the formatted `SenderUser` `MailboxEventBodySessionMessage`. If `enqueueMailboxEventWith` returns `RefusalPrecondition` (e.g., `Stopped` with `"resume it before sending a message"`, `Closing`, `Lost`, `Error`, `Destroying`, `StartupCleanup`, when not in an active move), roll back the entire transaction and map `RefusalPrecondition` to HTTP 409 with that exact message. Never alter `operator_away`.
- `LoadOpenDecisionCards()`: joins `decision_cards` with `sessions` (deriving visibility from the session's authoritative state instead of maintaining lifecycle withdraw hooks) and merges each open card's rows from `decision_card_appends` in `(created_at_ms ASC, request_id ASC)` order: returns `status = 'open'` cards for non-archived sessions whose disposition is runnable or `Stopped` (including the session's disposition so the UI labels `Stopped` cards `"Suspended — resume to answer"`), ordered deterministically by `(created_at_ms DESC, decision_id ASC)`.
- In `go/internal/store/database_operator_away.go:setWith`: on `away: false -> true`, inside the same `BEGIN IMMEDIATE` transaction, query active non-archived top-level sessions with one or more visible `open` Decision Cards and enqueue one `NewOperatorAwayOpenCards(headlines)` event (key `operator-away-cards-<session_id>-<new_rev>`, `Wake: true`, capped at 8 headlines). Explicitly note that `Wake: true` starts a turn in idle top-level sessions holding open cards on each away transition (including auto-AFK), matching how away-refusing pending forms wakes idle sessions today.


### Milestone 2: `propose_decision`, `append_decision_context`, and `withdraw_decision` MCP tools, daemon dispatch, and standing instructions


At the end of this milestone, top-level sessions with `mj-agents` registered can propose cards, append supplemental evidence/Q&A, and withdraw open cards (including inside Claude Plan mode without a blocking permission prompt), daemon dispatch enforces top-level identity via `store.LoadSubagent` and wakes mailbox delivery via `NotifyMailboxOutboxChanged()`, and standing instructions guide agents cleanly.

First, extend `go/internal/core/subagent.go`: add `SubagentToolActionProposeDecision`, `SubagentToolActionAppendDecisionContext`, and `SubagentToolActionWithdrawDecision` (`MutatesChildState() == false`), wire `SubagentToolActionToolName` and `DecodeSubagentToolAction`, and in `SubagentMcpRole.ToolNames` (`core/subagent.go:1672`) append `"propose_decision"`, `"append_decision_context"`, and `"withdraw_decision"` strictly for `SubagentMcpRoleParent`, `SubagentMcpRoleMessageOnly`, and the empty default role—never for `SubagentMcpRoleOrchestrator`, `SubagentMcpRoleChild`, or `SubagentMcpRoleFetchOnly`. Because `worker/acp_launch.go:460` derives Claude's `allowedTools` from `socket.toolNames()`, Claude sessions with `mj-agents` allow all three automatically, while shared Claude homes that skip `mj-agents` (`acp_launch.go:175-178`) omit all three tools and their instructions.

Second, add `proposeDecisionTool()`, `appendDecisionContextTool()`, and `withdrawDecisionTool()` in `go/internal/workermcp/subagent_mcp.go` wrapped in `readOnly(...)` (`annotations: { readOnlyHint: true }`, matching `handbackTool()` at `:1223-1244`), add JSON argument decoding/validation in `callWithBudgetAndOptions`, and update `workermcp/subagent_mcp_test.go` role expectations. State plainly in tool descriptions that `propose_decision` is non-blocking, creates immutable headline and options strictly for genuine decisions the agent will not make itself (honoring `.agents/docs/jev.md:28-37`, not optional post-delivery offers with workable defaults), returns immediately so the agent can continue independent work while waiting for the user's mailbox answer (noting mid-turn delivery on supported mailbox-hook launches and turn-end delivery otherwise), and that `append_decision_context` adds supplemental evidence or Q&A whereas changing the question or options requires withdrawing and proposing a new card.

Third, create `go/internal/daemon/daemon_decisions.go` and wire the three actions in `go/internal/daemon/daemon_delegation.go` and `go/internal/daemon/server_runtime_api.go` via `executeSubagentToolDurableWithPeer`. On `RespondDecision` (called from Milestone 3 HTTP handlers), acquire a labeled daemon upgrade admission (`"decision card response"`, matching `"session message outbox write"` in `enqueueSessionMessage`), run `store.RespondDecision`, and after commit call `NotifyMailboxOutboxChanged()` and invalidate the session's runtime feed projection so all connected clients update immediately.

Fourth, update `go/internal/core/session_instructions.go` (`serverInstructions` and `messageOnlyInstructions`, strictly gated on actual `mj-agents` registration) to guide top-level sessions to use `propose_decision` for genuine user decisions, append late evidence or Q&A with `append_decision_context`, call `withdraw_decision` and propose a fresh card if the question or options change, avoid repeating the card's question as closing prose, and continue disjoint work while waiting when available. Regenerate checked-in instruction goldens under `go/internal/worker/testdata/tests/golden/` and `go/internal/workerstaging/testdata/tests/golden/` with a Go-only divergence note in the commit body per `replay-brief.md`.


### Milestone 3: Independent sorted card publication, alerts via `web_push.CardEntries`, HTTP routes, and Go client


At the end of this milestone, sorted open `DecisionCards` publish live to TUI and Web snapshots/SSE deltas without touching `SessionAttentionNeedsInput` or reordering existing notifications, new open cards alert once per `decision_id` via existing TUI and web-push dedupe owners, and human HTTP endpoints + Go client methods support answering cards cleanly.

First, add `DecisionCards []core.DecisionCard` (already sorted by the daemon in display order: newest first, `decision_id` tiebreaker) to `client.RuntimeMetadata` (`go/internal/client/runtime_feed.go`) and `decision_cards` to `server.ViewerSnapshot`, `server_viewer_wire.go`, and SSE deltas (`server_viewer_feed.go`). In `go/internal/daemon/daemon_attention.go` (`update` and `projectStates`), keep `SessionAttention` and legacy `NotificationCards` strictly computed from worker/form/GLiDE/lifecycle facts—never forcing `SessionAttentionNeedsInput` for Decision Cards—while loading `LoadOpenDecisionCards()` into committed state and marking the affected `session_id` dirty on every DB card mutation (`Propose`, `Append`, `Withdraw`, `Respond`) so feed deltas publish immediately even when worker state is unchanged. Do not add `PriorityOrder`/`PriorityBand`/`PriorityItemKey` in Slice 1 (deferred to `#1891` so existing TUI and Playwright notification ordering stays untouched).

Second, wire per-card alert notifications cleanly using existing dedupe owners: in `go/internal/store/web_push.go:484-535` (`CardEntries`), emit a `PushEntry` keyed by `"decision:" + card.DecisionID` for each open card whose session does not have `NotificationsIgnored == true` (with `Text: &card.Headline`, `Kind: core.NotificationKindNeedsInput`), automatically reusing the web-push subsystem's existing pushed-identity deduplication with zero new state table. In `go/internal/cli/dashboard_surface.go:231-254`, trigger TUI desktop/bell alerts once per newly observed `decision_id` (suppressing muted sessions and in-place appends).

Third, add the human response endpoints. In `go/internal/server/server_actions.go`, add `ControllerActionRespondDecision{SessionID, DecisionID, Kind, OptionID, Note}` dispatched via `POST /api/v1/actions` (viewer-cookie authenticated for Web) to `RuntimeState.RespondDecision`. In `go/internal/server/server_api_dashboard.go` (`dashboardRoutes()`), register `POST /sessions/{session_id}/decisions/{decision_id}/respond` (accepting `{ kind, option_id, note }`, returning 200 with the updated `DecisionCard` or 409 Conflict with the refusal/conflict message). Never expose `respond` or `dismiss` as an MCP tool (stating honestly that this matches `submitHumanPrompt`'s trust boundary: container/remote agents have no bearer token while same-OS-user localhost agents can access `mj api-token`). In `go/internal/client/http_decisions.go`, add `RespondDecision` on `HttpDaemonClient` and wire it through the dashboard client interface used by `go/internal/cli/`.


### Milestone 4: Render Decision Cards above existing notifications in Go TUI and Web UI, asset sync, and real-harness verification


At the end of this milestone, both the Go TUI `NotificationsPane` (which sits above the conversation in `go/internal/tui/combined.go:5-8`) and the React Web `NotificationsView` render daemon-ordered Decision Cards directly above their unchanged existing notification lists, route quick reply and dismiss through `RespondDecision`, sync embedded web assets, and pass goldens, concurrency/crash/security tests, `tests/e2e/web`, and real-harness mid-turn + post-idle verification.

First, update the Go TUI (`go/internal/tui/notifications_pane.go`, `go/internal/tui/dashboard_sessions.go`, `go/internal/tui/session_view.go`, `go/internal/tui/actions.go`, `go/internal/cli/dashboard_actions.go`). Prepend daemon-sorted `metadata.DecisionCards` above the existing notification entries in `NotificationsPane` (keeping local `SkippedCard` as an ephemeral client-only overlay and keeping existing notification ordering unchanged). When the selected item is a `DecisionCard`, render: header with `DECISION` badge, workspace, session title, age, and live `● working` or `Suspended — resume to answer` indicator; bold headline and recommendation/summary; structured `table` (aligned columns in `uv.Buffer`) and wrapped `markdown` evidence blocks; numbered option rows (`1`–`9`) with bold label and muted consequence subtitle, requiring explicit confirmation so scrolling or navigation never submits an unintended option; collapsible `?1`–`?5` Q&A items toggled inline with zero latency; inline per-card `QuickReply` input whose unsent draft is keyed by `decision:<decision_id>` and whose submit dispatches `RespondDecision{Kind: "note", Note: text}` (never `DashboardActionNotificationReply` / `submitHumanPrompt`); `Dismiss` dispatching `RespondDecision{Kind: "dismiss"}`; `Go to Session`; and `Skip`. For `Stopped` (suspended) sessions, disable submit and show the actionable `"Resume session to answer"` affordance. In the Sessions sidebar (`dashboard_sessions.go` / `session_view.go`), show a `?` badge at presentation time when a session has open Decision Cards OR legacy `needs_input`, while never overwriting `×` (`failed`/`unreachable`).

Second, update the React Web UI (`web/src/api/types.ts`, `web/src/api/client.ts`, `web/src/stores/useSessionStore.ts`, `web/src/stores/selectors.ts`, `web/src/features/notifications/`). Add TypeScript mirrors of `DecisionCard`, `DecisionOption`, `DecisionQA`, `DecisionEvidenceBlock`, `DecisionResponseKind`, and optional `decision_cards?: DecisionCard[]` on snapshot/delta metadata (defaulting to `[]` when omitted by an older daemon). Render `DecisionCardItem.tsx` in daemon-published order above the existing `inboxItems` list in `NotificationsView.tsx` (preserving existing notification ordering so Playwright expectations stay intact), with formatted Markdown/tables, deliberate `⌘1`–`⌘9` option selection, expandable `?1`–`?5` Q&A chips with citations, inline Quick Reply dispatching `ControllerActionRespondDecision{kind: "note"}`, Dismiss dispatching `kind: "dismiss"`, suspended-session Resume affordance, and `Open Session ↗`. Update `useAttentionCount` / `selectors.ts` so the nav badge counts open Decision Cards without double-counting sessions. Build `web/` (`npm run build`) and run `go/scripts/sync-assets.sh` to update `go/internal/server/data/web/dist`.


## Concrete Steps


First, merge `origin/master` into the current checkout and confirm schema `189` is still the next free revision in `go/internal/store/database.go` and `go/internal/store/database_schema.go`.

All Go commands run from the repository root using `go/scripts/go-dev` for tests/vet and `go/scripts/build.sh` for runnable binaries. Run timestamp-sensitive TUI/chat goldens under `TZ=UTC`. Never run tests or manual checks against the user's default live Mjolnir instance.

After Milestone 1, run focused core and store tests:

    go/scripts/go-dev test -v ./internal/core -run 'TestDecision|TestMailboxSenderUser|TestMailboxOperatorAway'
    go/scripts/go-dev test -v ./internal/store -run 'TestDecision|TestOperatorAway|TestSchemaMigration189'

After Milestone 2, run MCP, worker launch/instructions, and daemon tests:

    go/scripts/go-dev test -v ./internal/workermcp -run 'TestProposeDecision|TestAppendDecisionContext|TestWithdrawDecision|TestRoleToolDefinitions'
    go/scripts/go-dev test -v ./internal/worker -run 'TestInstructions'
    go/scripts/go-dev test -v ./internal/workerstaging -run 'TestStagedSessionInstructions'
    go/scripts/go-dev test -v ./internal/daemon -run 'TestDecision|TestOperatorAway|TestMailboxDelivery'

When intentionally updating checked-in instruction or TUI goldens, run once with `MJ_UPDATE_GOLDEN=1`, inspect `git diff` on the golden files to confirm only intended lines changed, then rerun without `MJ_UPDATE_GOLDEN=1`.

After Milestone 3, run daemon attention, web-push, server, and client tests:

    go/scripts/go-dev test -v ./internal/daemon -run 'TestAttention|TestDecisionProjection'
    go/scripts/go-dev test -v ./internal/store -run 'TestWebPushDecisionCards'
    go/scripts/go-dev test -v ./internal/server -run 'TestDecision|TestViewer|TestAction'
    go/scripts/go-dev test -v ./internal/client -run 'TestDecision|TestRuntimeFeed'

After Milestone 4, validate Go TUI, Web UI, `tests/e2e/web`, asset sync, formatting, vet, and binaries:

    TZ=UTC go/scripts/go-dev test ./internal/tui -run 'TestNotificationsPane|TestGolden'
    npm --prefix web run typecheck
    npm --prefix web test
    npm --prefix web run build
    ./go/scripts/sync-assets.sh
    npm --prefix tests/e2e/web test
    npx --prefix tests/e2e/web playwright test --project=deterministic
    gofmt -l go/internal go/cmd
    go -C go/scripts/fmacheck run . ../..
    go/scripts/go-dev vet ./internal/...
    ./go/scripts/build.sh

For the real-harness end-to-end verification (never touching the default live instance):

    MJ_DATA_DIR=/tmp/mj-decisions-e2e/data MJ_CONFIG_DIR=/tmp/mj-decisions-e2e/config \
        ./go/bin/mj --instance decisions-e2e

Remove `/tmp/mj-decisions-e2e` after verification.


## Validation and Acceptance


Follow `AGENTS.md`'s testing rules: keep checked-in goldens, the schema migration check, high-value concurrency/crash/security regressions, and one real-binary end-to-end harness test covering both mid-turn and post-idle delivery.

Goldens and migration checks:

- Schema migration test proving `188 -> 189` forward upgrade, fresh `baseline.sql` + ladder ledger parity, `ON DELETE CASCADE` on hard delete, and trigger deletion on `destroyed_with_data_loss`.
- Tool-definition golden assertions in `go/internal/workermcp/subagent_mcp_test.go` covering every `SubagentMcpRole` (`Parent` and `MessageOnly` expose `propose_decision`, `append_decision_context`, and `withdraw_decision` with `readOnlyHint: true`; `Orchestrator`, `Child`, and `FetchOnly` do not).
- Standing-instruction goldens in `go/internal/worker/testdata/tests/golden/` and `go/internal/workerstaging/testdata/tests/golden/` confirming shared Claude homes without `mj-agents` omit card instructions.
- Mailbox golden/render assertions covering `MailboxEventBodyOperatorAway{OpenCards: ...}` (including `< 112` PlainText fallback via `prepareReviewOrReport`) and `SenderUser` decision responses.
- Checked-in `TZ=UTC` TUI notification-pane golden showing a `DecisionCard` rendered above existing notifications with table/Markdown evidence, numbered options, expanded `?1` Q&A, inline Quick Reply, and sidebar `?` presentation alongside a separate `failed` session whose `×` badge is preserved.

Tricky race, crash, lifecycle, and trust regressions:

- Crash-replay idempotence: simulate crash after `store.ProposeDecision` (including verifying cross-session `session_id` mismatch rejection on an existing `dec_<request_id>`), after parallel `store.AppendDecisionContext` calls A1 and A2 reordered across restart (proving `decision_card_appends(decision_id, request_id)` prevents double-append in any order and enforces whole-card `MaxElicitationBytes`), and after `store.WithdrawDecision` before `store.StoreDelegationResult`, then replay and prove zero duplicate rows, immutable options, and identical returned results.
- Concurrent response race: run two goroutines calling `RespondDecision` on the same open card—prove exactly one wins and enqueues one `mailbox_outbox` row, an identical retry returns the stored outcome without duplicate mail, and any differing `(kind, option_id, note)` returns HTTP 409 Conflict.
- AFK toggle race: race `SetOperatorAway(true/false)` against `ProposeDecision`—prove every card stays `open`, `operator_away: true` reflects the serialized transaction order, and `setWith` enqueues one extended `MailboxEventBodyOperatorAway{OpenCards: ...}` per active top-level session with open cards.
- Recipient admission & derived visibility: prove `RespondDecision` against a `Stopped` (suspended) session rolls back the answer and returns HTTP 409 (`"resume it before sending a message"`) with zero outbox row inserted; `RespondDecision` against a `Closing`/`Lost`/`Error` session rolls back and returns 409; `LoadOpenDecisionCards` hides cards on `Closing`/`Destroying`/`Lost`/`Error`/`StartupCleanup`/archived sessions, restores visibility if a session recovers from `Error`/`Lost`, and shows `Stopped` cards as suspended.
- Trust, size, and authority boundary: prove `SenderUser` decision response renders outside `<untrusted-mailbox-events>` while peer `send_message` text stays escaped with no user authority; prove quoted agent-authored option prose is isolated from user instruction; prove a card or append exceeding `core.MaxElicitationBytes` is rejected cleanly; and prove a managed sub-agent (`store.LoadSubagent`) calling `propose_decision` is rejected by daemon dispatch regardless of claimed role.
- Projection and push isolation: prove an open Decision Card on a `working` session appears immediately with `MJ_JEV_DISABLED=1`, never creates an empty legacy notification card or stale locator fetch, never masks `failed`/`unreachable`, keeps an idle worker `QuietAt == quiet`, and emits one `web_push.CardEntries` entry keyed by `"decision:" + decision_id` (suppressed when `NotificationsIgnored == true`, not re-alerted on `append_decision_context`).
- Web compatibility and e2e: prove `web/` renders cleanly when `decision_cards` is absent from a snapshot, renders and answers cards via `ControllerActionRespondDecision`, and passes both `web/` Vitest and `tests/e2e/web` node + deterministic Playwright suites.

Real-harness end-to-end acceptance (addressing `#1761`):

- Against an isolated built `go/bin/mj` + `go/bin/mj-worker` binary with a real Claude Code (including Plan mode to verify `readOnlyHint: true` avoids a blocking permission prompt) or Codex session, run two scenarios: (1) **mid-turn answer**, where the model calls `propose_decision` and continues running another tool while the human responds via HTTP `respond`, and (2) **post-idle answer** (the `#1761` failure mode), where the model calls `propose_decision`, finishes its turn, goes idle, and the human responds afterward selecting option `BETA` with a custom note—verifying in both cases that the real model receives the trusted `"Message from the user:"` mailbox event and acts on `BETA` plus the note without manual reprompting.


## Idempotence and Recovery


Schema migration `189` executes inside a single SQLite transaction on top of the `188` ladder and is re-entrant on already-migrated stores.

Create replay derives `decision_id = "dec_" + request_id` and checks `session_id` ownership; append replay uses `decision_card_appends(decision_id, request_id)` (`INSERT ... ON CONFLICT DO NOTHING`), which is idempotent under arbitrary parallel-append reordering across crashes; withdraw is idempotent by state (`withdrawn` returns `"withdrawn"`, `answered` returns `"already_answered"`); human answer replay uses compare-and-set on `status = 'open'` plus exact `(response_kind, chosen_option_id, response_note)` matching and deterministic outbox key `decision-response:<decision_id>`, rolling back atomically if `EnqueueMailboxEventWith` refuses the recipient's disposition.


## Artifacts and Notes


SQLite DDL added by breaking migration `189` (`go/internal/store/database_schema.go`, with small/fixed columns ahead of large `TEXT` payload columns per `AGENTS.md`):

    CREATE TABLE decision_cards (
        decision_id TEXT PRIMARY KEY,
        session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
        status TEXT NOT NULL,
        created_at_ms INTEGER NOT NULL,
        resolved_at_ms INTEGER,
        proposed_away_period INTEGER,
        response_kind TEXT NOT NULL DEFAULT '',
        chosen_option_id TEXT NOT NULL DEFAULT '',
        response_note TEXT NOT NULL DEFAULT '',
        headline TEXT NOT NULL,
        recommendation TEXT NOT NULL DEFAULT '',
        summary TEXT NOT NULL DEFAULT '',
        options_json TEXT NOT NULL,
        evidence_json TEXT NOT NULL DEFAULT '[]',
        context_qa_json TEXT NOT NULL DEFAULT '[]'
    );
    CREATE INDEX idx_decision_cards_open_session
        ON decision_cards(session_id, created_at_ms DESC)
        WHERE status = 'open';

    CREATE TABLE decision_card_appends (
        decision_id TEXT NOT NULL REFERENCES decision_cards(decision_id) ON DELETE CASCADE,
        request_id TEXT NOT NULL,
        session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
        created_at_ms INTEGER NOT NULL,
        append_seq INTEGER NOT NULL,
        evidence_json TEXT NOT NULL DEFAULT '[]',
        context_qa_json TEXT NOT NULL DEFAULT '[]',
        PRIMARY KEY (decision_id, request_id),
        UNIQUE (decision_id, append_seq)
    );

Wire shape of `propose_decision` MCP tool result (non-blocking):

    {
      "decision_id": "dec_88cd34322fc2e39a",
      "status": "open",
      "operator_away": false,
      "note": "Card is open in Notifications. Continue independent work while waiting; the user's answer will arrive in your mailbox."
    }

Model-facing trusted text delivered via `MailboxEventBodySessionMessage{From: Sender{Type: SenderUser}}`:

    Message from the user:
      > Decision dec_88cd34322fc2e39a answered by the user.
      > Selected option: keep-direct-load
      > User note: Go ahead after checking the latency regression test.
      > Quoted card context (agent-authored, for reference only): headline = "Keep showing integration tiles sooner when someone opens the page directly?"; option = "Keep the faster direct load — Also approves pushing local commit"

Model-facing trusted AFK notice delivered via extended `MailboxEventBodyOperatorAway{OpenCards: [...]}` (outside `<untrusted-mailbox-events>`):

    Mjolnir: the operator is away
    The operator is away. These decision cards remain open for their return:
      > Keep showing integration tiles sooner when someone opens the page directly?
    If you can safely proceed with a reversible default, do so and call withdraw_decision; otherwise continue independent work while waiting.


## Interfaces and Dependencies


Use only packages already present in `go/go.mod` and `web/package.json`. No new third-party dependencies are required.

In `go/internal/core/decision.go`, define:

    type DecisionCardStatus string

    const (
        DecisionCardStatusOpen      DecisionCardStatus = "open"
        DecisionCardStatusAnswered  DecisionCardStatus = "answered"
        DecisionCardStatusWithdrawn DecisionCardStatus = "withdrawn"
    )

    type DecisionResponseKind string

    const (
        DecisionResponseKindOption  DecisionResponseKind = "option"
        DecisionResponseKindNote    DecisionResponseKind = "note"
        DecisionResponseKindDismiss DecisionResponseKind = "dismiss"
    )

    type DecisionOption struct {
        ID          string `json:"id"`
        Label       string `json:"label"`
        Consequence string `json:"consequence,omitempty"`
        Recommended bool   `json:"recommended,omitempty"`
    }

    type DecisionQA struct {
        ID       string `json:"id"`
        Question string `json:"question"`
        Answer   string `json:"answer"`
        Citation string `json:"citation,omitempty"`
    }

    //sumtype:decl
    type DecisionEvidenceBlock interface{ isDecisionEvidenceBlock() }

    type DecisionEvidenceTable struct {
        Title   string     `json:"title,omitempty"`
        Headers []string   `json:"headers"`
        Rows    [][]string `json:"rows"`
        Note    string     `json:"note,omitempty"`
    }

    type DecisionEvidenceMarkdown struct {
        Title string `json:"title,omitempty"`
        Text  string `json:"text"`
    }

    type DecisionCard struct {
        DecisionID     string                  `json:"decision_id"`
        SessionID      string                  `json:"session_id"`
        Status         DecisionCardStatus      `json:"status"`
        CreatedAtMs    int64                   `json:"created_at_ms"`
        UpdatedAtMs    int64                   `json:"updated_at_ms"`
        ResolvedAtMs   *int64                  `json:"resolved_at_ms,omitempty"`
        ResponseKind   DecisionResponseKind    `json:"response_kind,omitempty"`
        ChosenOptionID string                  `json:"chosen_option_id,omitempty"`
        ResponseNote   string                  `json:"response_note,omitempty"`
        Headline       string                  `json:"headline"`
        Recommendation string                  `json:"recommendation,omitempty"`
        Summary        string                  `json:"summary,omitempty"`
        Options        []DecisionOption        `json:"options"`
        Evidence       []DecisionEvidenceBlock `json:"evidence,omitempty"`
        ContextQA      []DecisionQA            `json:"context_qa,omitempty"`
    }

    func ValidateDecisionProposal(input DecisionProposalInput) error
    func ValidateDecisionCardSize(card DecisionCard) error
    func FormatDecisionResponseMailboxText(card DecisionCard, kind DecisionResponseKind, optionID, note string) string

In `go/internal/core/mailbox.go` and `go/internal/core/relay.go`, extend:

    const RelayOperatorAwayOpenCardsProtocol uint32 = 112 // take next free number after merging origin/master

    type MailboxEventBodyOperatorAway struct {
        Request   string   `json:"request"`
        OpenCards []string `json:"open_cards,omitempty"`
    }

    func NewOperatorAwayForm(request string) MailboxEventBodyOperatorAway
    func NewOperatorAwayOpenCards(openCards []string) MailboxEventBodyOperatorAway

In `go/internal/store/database_decisions.go`, define:

    type ProposeDecisionOutcome struct {
        Card         core.DecisionCard
        OperatorAway bool
    }

    type WithdrawDecisionOutcome struct {
        Status string
        Card   core.DecisionCard
    }

    type RespondDecisionOutcome struct {
        Card      core.DecisionCard
        Duplicate bool
    }

    type VisibleDecisionCard struct {
        Card        core.DecisionCard
        Suspended   bool
    }

    func ProposeDecision(input ProposeDecisionInput) (ProposeDecisionOutcome, error)
    func AppendDecisionContext(input AppendDecisionContextInput) (core.DecisionCard, error)
    func WithdrawDecision(sessionID, decisionID string) (WithdrawDecisionOutcome, error)
    func RespondDecision(input RespondDecisionInput) (RespondDecisionOutcome, error)
    func LoadOpenDecisionCards() ([]VisibleDecisionCard, error)

In `go/internal/server/server_api_dashboard.go` and `go/internal/server/server_actions.go`, expose:

    POST /api/v1/sessions/{session_id}/decisions/{decision_id}/respond
    ControllerActionRespondDecision{SessionID, DecisionID, Kind, OptionID, Note}

In `web/src/api/types.ts`, mirror `DecisionCard`, `DecisionOption`, `DecisionQA`, `DecisionEvidenceBlock`, `DecisionResponseKind`, and add optional `decision_cards?: DecisionCard[]` to snapshot and delta metadata.


---


Revision note (2026-12-08, revision 3): Applied MJ Advisor's re-check findings and two user-directed improvements. First, instead of sending an untrusted `PlainText` event for open-card AFK notices, extended `MailboxEventBodyOperatorAway` with optional `OpenCards []string` gated by `RelayOperatorAwayOpenCardsProtocol = 112` (keeping trusted operator-presence rendering outside `<untrusted-mailbox-events>` and preserving `189` breaking schema compatibility, while explicitly noting `Wake: true` wakes idle leads on away transitions). Second, instead of full-replace mutation guarded by an `updated_at_ms` conflict check, made `propose_decision` create-only with immutable headline/options and added append-only `append_decision_context` (with `withdraw_decision` + `propose_decision` for option changes). Third, adopted all remaining MJ Advisor items: delegated recipient-disposition admission directly to `store.EnqueueMailboxEventWith` inside `RespondDecision`; replaced lifecycle withdraw hooks with derived visibility in `LoadOpenDecisionCards` joining `sessions`; reordered `decision_cards` columns so large `TEXT` fields sit last; moved `PriorityOrder`/`PriorityBand`/`PriorityItemKey` and known prose-`?` duplication handling to `#1891`; bounded serialized card size to `core.MaxElicitationBytes` (`64 KiB`); reused `store/web_push.go:CardEntries` for push dedupe; added labeled upgrade admission (`"decision card response"`) and `NotifyMailboxOutboxChanged()`; removed redundant `withdrawn_request_id`; added create-replay `session_id` check; and expanded real-harness E2E acceptance to cover both mid-turn and post-idle delivery.

Revision note (2026-12-08, revision 4): Folded in MJ Advisor's final sign-off fixes ("No further round needed"): kept `Request` required (`json:"request"`, no `omitempty`) on `MailboxEventBodyOperatorAway` with two explicit constructors (`NewOperatorAwayForm` and `NewOperatorAwayOpenCards`), explicit `transcriptLine` branching, and documented quiet-transcript skipping at `transcript/projection_observation.go:1240`; replaced `last_append_request_id` on `decision_cards` with a `decision_card_appends(decision_id, request_id)` table (`INSERT ... ON CONFLICT DO NOTHING`) for order-independent append idempotence across parallel crashes, checking the whole materialized card against `core.MaxElicitationBytes`; and updated standing-instruction wording for append vs withdraw-and-repropose.

Revision note (2026-12-09, revision 5): Recorded real-harness Claude Code E2E results and Round 1 before-push review fixes (`append_seq` commit ordering + `UNIQUE(decision_id, append_seq)` on `decision_card_appends`; write-time unique append-stable Q&A IDs via `core.AssignDecisionQAIDs` plus disjoint `id:`/`idx:` keys in TUI and Web; `Alt+1`–`Alt+9` / `Alt+q 1–9` TUI shortcuts keeping Quick Reply literal; and removing duplicate client-side decision alert scheduling so terminal decision alerts flow exclusively through the durable `AlertEvent` stream).

Revision note (2026-12-09, revision 6): Recorded Round 2 before-push review fixes: added `proposed_away_period` on `decision_cards`, extended `MailboxEventBodyOperatorBack` with `OpenCards` (protocol `112`), and reconciled away/back card notices atomically in `setWith` via `core.ApplyRow` pruning (deleting unattempted away notices on operator return, marking in-flight attempts uncertain + sending return notice, and delivering non-waking `operator-back-cards` or combined `operator-back` notices for active open cards); replaced TUI evidence-table cell truncation with multi-line wrapped columns and stacked key-value overflow in narrow terminals.

Revision note (2026-12-09, revision 7): Recorded Round 3 structural fixes approved by Jonathan: dropped merging `OpenCards` onto form-refusal `operator-back-*` events so `MailboxEventBodyOperatorBack` stays strictly one-of (`Requests` or `OpenCards`) and `pruneCardNotices` covers 100% of undelivered card return notices on re-away; moved `DecisionCards` out of `RuntimeMetadata` and `ViewerSnapshot` wire JSON onto `RuntimeProjection` (`json:"-"` `SnapshotMap`), added cursor-pinned NDJSON catch-up (`POST /api/v1/decision-cards/stream`) + incremental `RuntimeDelta.DecisionCards` `KeyChanges` with `MaxFrameBytes/2` burst reset fallback for TUI/daemon clients, and streamed per-card SSE frames (`decision_cards_reset`, `decision_card`, `decision_cards_synced`, `decision_card_removed`) for Web UI so no total open-card ceiling exists and only a single card ever needs to fit under 8 MiB; added `os.ErrNotExist` handling in `LoadOpenDecisionCards` for uninitialized data dirs and preserved `AlertHighSequence` across `resetRequired` catch-up retries.

Revision note (2026-12-09, revision 8): Recorded Round 4 before-push review fixes: shared unchanged `*core.DecisionCard` entries across retained runtime history snapshots and skipped SQLite reloads when `store.DecisionCardsRevision()`, DB path, and session visibility are unchanged; streamed browser SSE catch-up frames one-by-one via `viewerFeed.write` so disconnected clients abort immediately without marshaling remaining cards; accumulated Web catch-up cards in a `Map` and sorted/published once on `decision_cards_synced`; and introduced `RuntimeReplica.PublishedAlertSequence` / `AlertFrontier()` / `TakePublication()` so concurrent tail-cursor expiration during card catch-up can never drop pending terminal alerts. Overrode Reviewer 2's 64 KiB cap finding as intentional for Slice 1 text cards.

Revision note (2026-12-09, revision 9): Recorded Round 5 before-push review fixes: replaced full-batch `SerdeJSON(changes.DecisionCards)` sizing in `daemon_feed.go` (`frameForSubagentParents` and `retain`) with entry-by-entry `decisionCardDeltaBytes` that stops immediately on budget exhaustion; added `PushEntry.URL` so decision push notifications open `/#notifications` instead of `/#conversation/<id>`; and added `core.ValidateDecisionResponseBudget` before `UPDATE decision_cards` in `respondDecisionWith` (mapped to HTTP 400 in `decisionResponseError`) so responses exceeding the worker's 1 MiB relay command/mailbox budget are rejected before resolving the card.

Revision note (2026-12-09, revision 10): Recorded Round 6 structural fixes approved by Jonathan: extended schema 189 in place with `change_seq INTEGER NOT NULL`, `idx_decision_cards_change_seq`, and 1-row `decision_card_sequence` so every committed card mutation takes the next monotonic SQLite sequence without a separate in-memory log and `captureRuntime` reads only `WHERE d.change_seq > ?1` (plus `LoadDecisionCardDelta` for sessions whose visibility changed, via a persistent per-session card index) instead of reloading the full open table; and extended `POST /api/v1/decision-cards/stream` with optional `from` cursor and `{removed}` NDJSON lines plus `RuntimeDelta.DecisionCardsDeferred` / `RuntimeReplica.DecisionCardsDeltaFrom` so terminal card bursts exceeding 4 MiB keep the delta and stream only the intervening card additions, updates, and removals without resetting the snapshot or re-downloading unchanged cards.

Revision note (2026-12-09, revision 11): Recorded Round 7 before-push review fixes: moved card visibility and `Suspended` derivation in `daemon_feed.go` strictly onto the captured `full.Records` snapshot (`core.DecisionSessionVisible`) using raw `decision_cards`-only SQLite reads (`LoadRawOpenDecisionCardsSnapshot` / `LoadRawDecisionCardDelta`) so visibility and cache invalidation share one committed snapshot and session state transitions cost zero SQLite reads; replaced per-poll card scanning in `ScopedProjection.Advance` with incremental `decisionCounts` (`SnapshotMap[string, int]`) advanced via `DecisionCards.Changes`; and bracketed streamed SSE card deltas with `decision_cards_batch` … `decision_cards_synced` so the browser accumulates burst changes in a `Map` and sorts/publishes once (with O(N) ordered insertion for standalone single frames).

Revision note (2026-12-09, revision 12): Recorded Round 8 review disposition: overrode Reviewer 1's >16 MiB `historyBytes` eviction finding (`ResetRequired` + NDJSON catch-up already recovers cleanly without adding a second card-history ring), and fixed the two everyday UX/reconnect P2s — `RuntimeReplica.Apply(RuntimeFrameSnapshot)` now preserves held Decision Cards and their cursor base across same-daemon scope-change snapshots (zero HTTP calls when unchanged, incremental delta stream when newer), and the browser SSE stream tracks `decisionCardsCursor` via `cards_since` on `/api/v1/viewer/events` plus `decision_cards_changed` on delta frames so tab wakes and reconnects resume incrementally while interrupted batches recover via catch-up.

Revision note (2026-12-09, revision 13): Recorded Round 9 review disposition approved by Jonathan (Option 1): overrode the mid-batch browser disconnect catch-up finding (`since != cards_since`), added `idx_decision_cards_session` and `idx_decision_card_appends_session` to schema 189 so session deletion/destruction triggers use index seeks across resolved history, and added `publishDecisionCards` in `pollers_remote.go` so unrelated runtime updates skip copying and sorting an unchanged `SnapshotMap` deck.

Revision note (2026-12-09, revision 14): Recorded Round 10 review fixes: split `CommandIdNotificationSend` (Quick Reply `Send` button) from `CommandIdNotificationDefault` (Enter) in `tui/decision_cards.go` so `Send` stays disabled on a blank draft and always submits a note regardless of any highlighted option while `Confirm option N` and Enter still confirm the option; and treated `SessionStateDestroyedWithDataLoss` as gone in `daemon_feed.go:readOpenDecisionCards` so trigger-deleted cards are evicted from `rawOpenDecisionCards` and `rawOpenDecisionCardsBySession` even though the session record remains.
