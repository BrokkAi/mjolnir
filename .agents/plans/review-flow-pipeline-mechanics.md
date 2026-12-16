# Before-Push Code Review Slice 2: Blocked-Reviewer Verdicts, Dirty-Tree Override Capture, Durable Review Provenance, and Clarifying Check-In Questions

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is checked into `.agents/plans/review-flow-pipeline-mechanics.md` and must be maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

A five-day forensic audit of Mjolnir development sessions (December 10–15, 2026) uncovered four concrete mechanical defects in Mjolnir's before-push code review pipeline that cause unnecessary review friction, false findings rounds, premature gate unlocks, and operational blind spots:

1. **Reviewer environment/tool failures are misclassified as complete `findings`:** In `go/internal/review/verdict.go`, any non-empty reviewer reply other than exact `No findings.` becomes `ReviewVerdictFindings`. On December 14 (`68dca3b0`, review groups `review-group-bb29c838b44ad2067eefc7c1a94e879d` and `review-group-c92aac0fdc27cb0109350087381ba90e`), Reviewer 2's shell hung even on `pwd`, so it replied `"Review incomplete: every read-only shell command hung..."` and `"Review blocked: the command environment hangs..."`. Both were recorded as complete findings verdicts, blocking pushes and incrementing the review round counter instead of being handled as reviewer failures.
2. **Partial-result editing collides with `override_review`:** Standing review instructions tell primary agents to begin editing fixes as soon as Reviewer 1's partial verdict arrives while waiting for the final verdict before calling `override_review`. Yet `override_review` calls `captureOverriddenTrees`, which runs a full `CapturePushableCommits` check including `git status --porcelain --untracked-files=no -z` and refuses dirty tracked files before ever checking `HEAD`. On December 14 (`5216bc8f`), a session following partial-result guidance had `override_review` refused with 16 dirty tracked paths even though `HEAD` had not moved.
3. **Durable review provenance is lost when daemon logs rotate:** `review_reports` stores per-reviewer rows keyed `(parent_session_id, review_id, role)` and records neither repository root, chain round, base/head/tree commits, stacked scope, diff size (`changed_files`, `changed_lines`), verdict completeness, check-in arming, nor override timestamps/counts. Because daemon tracing logs rotate after roughly 48 hours, historical review-chain trajectories and pause outcomes cannot be queried reliably from `mj.sqlite3`.
4. **Clarifying questions on `review_checkin` cards silently unlock the paused review gate:** Today, sending a text note in a `review_checkin` card's Quick Reply closes the card (`status='answered'`) and immediately calls `RecordRootCheckinForDecision`, unlocking `request_review` and `override_review`. Across 44 note-only replies on Dec 10–15 Mjolnir check-in cards, roughly 37 were explicit directives where immediate resume was desired (*"Just use the inline view everywhere"*), while roughly 7 were clarifying questions (*"what is 'workspace close'?"*) typed from Priority (Decisions) where closing the card and unlocking the review gate was unintended.

This plan lands **four small, independently reviewed and pushed commits on `master`** (in order, after `.agents/plans/review-flow-blind-oracle-and-cadence.md` lands):

1. **Milestone 1 (Blocked-reviewer verdict classification):** Reviewers are instructed across all three reviewer-output contracts (`review_rubric.md`, `reviewerInstructions`, and `handbackInstruction`) to reply with `Review blocked: <concise reason>` when environment failures prevent inspecting the workspace, and `ReviewOutputVerdict` classifies outputs whose first non-empty line starts with `Review blocked:` or `Review incomplete:` as `ReviewVerdictFailed` (stripping the redundant prefix from `Reason`).
2. **Milestone 2 (Dirty-tree `override_review` via `CaptureScopeOverrideTrees`):** `override_review` recaptures only `HEAD` and `HEAD^{tree}` per reviewed root using a new `CaptureScopeOverrideTrees` (`"override_trees"`) value on the existing `ReviewerRequestCaptureDelta.Scope` field (gated on the next free relay protocol version, currently `122`), allowing partial-result tracked edits when `HEAD^{tree}` still matches the reviewed verdict while still refusing any committed `HEAD^{tree}` change and keeping Git pre-push hook tree gating unchanged.
3. **Milestone 3 (Durable `review_runs` provenance + `decision_cards.review_id`):** An additive compatible SQLite migration (next free revision, currently `206` after `workCompleteRevision = 205`; no `baseline.sql` edit, no `minimum_compatible_version` bump) adds `review_runs` keyed `(parent_session_id, review_id, root)` and nullable `decision_cards.review_id`, persisted atomically inside review delivery, override finish, and check-in card proposal transactions.
4. **Milestone 4 (Clarifying-question action `Ask (keep paused)` on open `review_checkin` cards):** An additive compatible SQLite migration (next free revision after Milestone 3, currently `207`; no `baseline.sql` edit, no `minimum_compatible_version` bump) adds nullable `decision_card_appends.user_question`, and a dedicated idempotent `ask-decision-question` action + HTTP route lets users in TUI and Web/Desktop Priority views click **Ask (keep paused)** alongside **Steer & resume**, recording the question on the card and waking the agent via mailbox (`Source: "decision-question"`) while leaving `status='open'` and the review gate paused.

Note on reviewer model configuration: this plan does not modify `[review].reviewers` or `[subagents.*]` user settings.

## Progress

- [x] (2026-12-15 23:09Z) Synced clone to `origin/master` (`d6eb2877f8`) and mapped all Slice 2 seams across `core`, `client`, `sessionruntime`, `workerreview`, `worker`, `review`, `reviewhost`, `store`, `server`, `daemon`, `cli`, `tui`, and `web`.
- [x] (2026-12-15 23:14Z) Authored initial ExecPlan `.agents/plans/review-flow-pipeline-mechanics.md`.
- [x] (2026-12-15 23:35Z) Completed two-oracle review (`gpt-6.3-astra` and `fable`), verified every finding against HEAD `d6eb2877f8`, and revised this ExecPlan to: split delivery into 4 independent small commits; replace `AllowDirtyTracked` with `CaptureScopeOverrideTrees`; update all three reviewer output contracts and give leading blocked markers precedence; remove incorrect `baseline.sql` edits and move card linkage to `decision_cards.review_id`; settle every `ask-decision-question` wire, store, idempotency, TUI flight, and Web detail; and fix every test filter and schema/protocol numbering rule.
- [x] Milestone 1: Blocked-reviewer verdict classification (`Review blocked:` / `Review incomplete:`) — implement, test, review, and push.
- [x] Milestone 2: Dirty-tree `override_review` via `CaptureScopeOverrideTrees` — implement, test, review, and push.
- [x] Milestone 3: Implement, test and review durable `review_runs` and `decision_cards.review_id`.
- [x] Published M3 as 38bd9dbfb3 after the user approved the verified baseline failures in #2165 and #2166.
- [x] Milestone 4: Implement Ask, update translations, rebuild the web viewer and exercise the focused checks and deterministic browser suite.
- [x] (2026-12-16 02:20Z) Completed integrated validation and published M4 through 6724d06581 after clean review, with the user-approved baseline failures in #2165 and #2166.

## Surprises & Discoveries

- M4 review found that the 64 KiB limit on a whole card could prevent a question or the corresponding answer. Reserving room for replies still excluded large cards. At the third review check-in the user directed us to remove the limit. The dashboard already streams deferred cards outside the runtime snapshot. The worker receives a mailbox message with the decision ID and quoted context, without the accumulated evidence or Q&A. The relay still checks that message. The terminal places both check-in actions below the editor and wraps them by their translated widths. At the round-five check-in the user chose to wrap individual labels that exceed the pane width. The renderer clips a single click target to the visible lines of each wrapped action. French regressions cover the draft, both action labels, and clicking a continuation after scrolling the first row out of view. Suspended cards retain Resume and navigation.

- Observation: `go/internal/store/data/database/baseline.sql` is the frozen revision-185 snapshot, NOT HEAD schema 205; fresh stores initialize from `baseline.sql` and replay migrations 186..HEAD on top (`decision_cards` was added at rev 189, `descendant_interrupts` at rev 204, and `workCompleteRevision` at rev 205).
  Evidence: `go/internal/store/data/database/baseline.sql:1-8`, `go/internal/store/database.go:33-54`, and `go/internal/store/database_schema.go:1072-1080,5808-5826,6261-6283`. Neither Milestone 3 nor Milestone 4 edits `baseline.sql`.
- Observation: `ReviewerRequestCaptureDelta` already carries a `Scope CaptureScope` field (`go/internal/core/relay_protocol.go:909-911,3798-3807`) and decodes with plain `json.Unmarshal` (not strict unknown-field rejection: `relay_protocol.go:3819-3827,3895`), while old workers ignore `Scope` in `go/internal/worker/worker_runtime_review_capture.go:73-74`.
  Evidence: Direct inspection of `core/relay_protocol.go:1280-1317,3798-3827`, `sessionruntime/session_manager_actor.go:3051-3056`, and `sessionruntime/worker_client_reviewer.go:29-46`. Reusing `Scope: CaptureScopeOverrideTrees` (`"override_trees"`) checked first in `RelayRequestMinimumProtocol` adds zero new wire fields on `ReviewerRequestCaptureDelta`, skips unnecessary diff/base/remote/start-ref work during `override_review`, and makes it structurally impossible for `request_review` to accept dirty tracked files.
- Observation: `IsDecisionResponse()` (`go/internal/core/decision.go:405-411`) checks ONLY `e.Source == "decision"` and `body.From.Type == SenderUser` — it does not inspect the event key.
  Evidence: Reusing `Source: "decision"` for a clarifying question would make `client/transcript.go:186,520,638` render it as a terminal answer and make `reviewhost/review_host_reviewer.go:493-520` seed it as the user's latest decision. Using a distinct `Source: "decision-question"` cleanly separates clarifying questions from terminal decision responses while keeping user trust via `SenderUser` (`core/mailbox.go:1258-1264`).
- Observation: `decision_cards.response_kind` has no SQL `CHECK` constraint (`go/internal/store/database_schema.go:5811`), and `decision_card_appends` already has `PRIMARY KEY(decision_id, request_id)` and `UNIQUE(decision_id, append_seq)` (`database_schema.go:5822-5826`), with zero `SELECT *` queries in `database_decisions.go`.
  Evidence: Direct inspection of `database_schema.go:5808-5826` and `database_decisions.go:60-101,240-292`. A dedicated `ask-decision-question` action avoids routing through `HostEventRespondReviewCheckin` (which unlocks gates), and adding nullable `user_question TEXT` to `decision_card_appends` provides idempotency, refresh persistence, and live-feed updates in the existing two-query card load while remaining backward-compatible with older readers.
- Observation: `DecisionResponseFinished` in `go/internal/tui/decision_cards.go:460-487` marks a card done until the feed removes it—which never happens for an Ask action because the card stays open!
  Evidence: Direct inspection of `tui/decision_cards.go:460-487`. The Ask success handler must remove its in-flight state and clear only the unchanged submitted draft so the user can still steer or ask again immediately.
- Observation: Three separate prompts—not one—define the reviewer output contract: `go/internal/core/assets/instructions/review_rubric.md:64-66`, `go/internal/core/session_instructions.go:205-208` (`reviewerInstructions`, which also feeds the reviewer child's handback tool description), and `go/internal/reviewhost/review_host_reviewer_child.go:23` (`handbackInstruction`). Also `go/internal/review/driver.go:569` prepends `"Review failed: "` to `ReviewVerdictFailed.Reason`.
  Evidence: Direct inspection of all three files and `driver.go:509-570`. Updating all three prompts and stripping the `"Review blocked:"` / `"Review incomplete:"` prefix from `Reason` keeps the reviewer contract consistent and avoids `"Review failed: Review blocked: ..."` duplication.
- Observation: At review verdict delivery time (`go/internal/store/database_review_delivery.go:124-162`), no check-in Decision Card exists yet—the primary proposes one later and may withdraw and replace it. Moreover, `OperationRequestDeclineFindings` (`go/internal/reviewhost/review_host_operations.go:227-251`) runs *before* the worker writes the override Git ref, whereas `OperationRequestFinishOverride` (`:252-273`) is the acknowledged retirement save after the worker ref succeeds.
  Evidence: Direct inspection of `database_review_delivery.go:110-186`, `review_host_override_push.go:152-186`, and `review_host_operations.go:227-274`. Linking cards via nullable `decision_cards.review_id` (populated from `state.ReviewChains[root].LastCountedReviewID` in `ProposeReviewCheckinDecision`) and updating `review_runs` only in `OperationRequestFinishOverride` makes provenance exact and crash-safe.
- Observation: Actual Git override refs written by `checkpoint.RecordOverriddenTree` / `RecordStackedOverriddenTree` and verified by `workerreview/hook.go:205-211,305-321` are `refs/mj/overridden/<tree>` and `refs/mj/overridden-stacked/<destination-id>/<tree>`, and finishing an override retires the entire selected `PushFindingsRecord` (so a second `override_review` without a new verdict returns `"no findings verdict is pending; call request_review"`).
  Evidence: Direct inspection of `workerreview/hook.go:205-211,305-321` and `review_host_operations.go:252-273`.

## Decision Log

- Decision: Split Slice 2 into four independent small commits pushed sequentially on `master` (M1 blocked reviewer → M2 dirty-tree override → M3 durable `review_runs` + `decision_cards.review_id` → M4 `Ask (keep paused)`), rather than bundling all four unrelated subsystems into one large commit.
  Rationale: Directly honors our own small-slice review rule from Slice 1, keeps each review diff focused and fast, and cleanly separates SQLite migrations so no revision is ever modified after landing.
  Date/Author: 2026-12-15 / coordinator + oracle panel (`fable`).
- Decision: Implement Milestone 1 (`Review blocked:` / `Review incomplete:`) by giving a leading first-line sentinel precedence over any partial findings in the body, stripping optional paired Markdown wrapper punctuation (`*`, `_`, `` ` ``, `#`, `>`, spaces) before the prefix check, stripping the sentinel prefix from `Reason`, and updating all three reviewer output contracts (`review_rubric.md`, `reviewerInstructions`, `handbackInstruction`).
  Rationale: If a reviewer explicitly leads with `Review blocked:` or `Review incomplete:`, it is stating it could not inspect the full diff—treating partial bullets in that reply as a complete, overridable verdict would increment the round counter and allow overriding an unreviewed diff. Real reports that begin with findings and mention "blocked" later in prose stay `ReviewVerdictFindings`. Stripping the prefix avoids `"Review failed: Review blocked: ..."`.
  Date/Author: 2026-12-15 / coordinator + oracle panel (`gpt-6.3-astra` + `fable`).
- Decision: Implement Milestone 2 using `CaptureScopeOverrideTrees CaptureScope = "override_trees"` on `ReviewerRequestCaptureDelta.Scope` (gated on the next free relay protocol version, `RelayOverrideTreesProtocol`, currently `122`, checked first in `RelayRequestMinimumProtocol`) and `OverrideTreesOnly bool` on `client.ReviewerActionCaptureDelta`, calling a small `workerreview.CaptureOverrideTree(git, root)` helper (`resolveHead` + `treeOf(head)` on the resolved commit ID) rather than adding `AllowDirtyTracked` to full `CapturePushableCommits`.
  Rationale: Adds zero new fields to `ReviewerRequestCaptureDelta`, reuses `RelayResponsePayloadReviewDelta`, eliminates unnecessary `git diff`/base/remote/start-ref work and failure modes during `override_review`, guarantees `request_review` (`CaptureScopePushableCommits`) can never accidentally accept dirty tracked files, and preserves exact `HEAD^{tree}` verification and same-tree amend head tracking. Note: for pre-`BaseCommits` historic findings without recorded base commits, the override notice shows `"?"` instead of recomputing a fresh base, which is more accurate.
  Date/Author: 2026-12-15 / coordinator + oracle panel (`gpt-6.3-astra`).
- Decision: In Milestone 3, add `review_runs` (with `finished_at_ms`, `overridden_at_ms`, `complete`, `stacked`, `current_tree`, and `review_runs_finished_at_ms` index) AND nullable `decision_cards.review_id` in one compatible migration at the next free schema revision (currently `206` after `workCompleteRevision = 205`, no `baseline.sql` edit, floor stays `201`), dropping `checkin_decision_id` from `review_runs`. Write `review_runs` inside `deliverReviewVerdictWith` (`ON CONFLICT DO NOTHING`) and update `override_count`/`overridden_at_ms` only inside the acknowledged `OperationRequestFinishOverride` save transaction (`SET ... WHERE overridden_at_ms IS NULL`).
  Rationale: No check-in card exists at delivery time, and cards can be withdrawn and replaced; storing `review_id` on `decision_cards` links every check-in card (including replacements) to `(session_id, review_id, review_root)` even after chain resets. Recording override provenance at `OperationRequestFinishOverride` ensures failed worker ref writes never record false overrides, and idempotent `SET` handles crash retries and pre-migration zero-row updates cleanly.
  Date/Author: 2026-12-15 / coordinator + oracle panel (`gpt-6.3-astra` + `fable`).
- Decision: In Milestone 4, implement a dedicated non-terminal `ask-decision-question` action + `POST /api/v1/sessions/{session_id}/decisions/{decision_id}/ask` HTTP route (keeping `respond-decision` with `kind: "note"` as **Steer & resume**), persisting `user_question TEXT` on `decision_card_appends` at the next free schema revision after Milestone 3 (currently `207`, compatible, no `baseline.sql` edit, floor stays `201`), using client-generated `request_id` namespaced as `"ask:" + requestID` for idempotency and mailbox `Source: "decision-question"` (`SenderUser`) so `IsDecisionResponse()` is never triggered.
  Rationale: Considered two smaller alternatives raised by `fable` (relabeling `Send` → `Steer & resume` with a hint to open the session, or mailbox-only without on-card persistence). Because the user triages dozens of sessions from Priority (Decisions), staying inside Priority without switching sessions—and seeing `"You asked: ..."` immediately across refreshes without wondering whether a question was sent—justifies the single nullable column on `decision_card_appends` while keeping zero coupling to `turn_review_state` or `reviewHost`.
  Date/Author: 2026-12-15 / coordinator + oracle panel (`gpt-6.3-astra` + `fable`).

## Outcomes & Retrospective

M1 classifies blocked reports before synthesis. The host test exercises the driver and durable delivery together, with both completion orders and both clean and findings peers.

M2 uses the worker relay’s protocol boundary to limit committed-tree capture to new workers. Real Git fixtures cover staged and unstaged edits, same-tree amendments and push-hook enforcement.

M3 passed review and the store and reviewhost suites. The user approved publication with the existing TestTurnStatusCorpus failure ([#2165](https://github.com/BrokkAi/mjolnir/issues/2165)). All 90 discrepancies also occur on an unmodified archive of d78cffc678. M3 reuses one per-root record for logging and storage. The acknowledged save carries override counts only after the worker records the ref. Both single-card and open-card reads already use readDecision.

M4 uses the existing card append sequence and mailbox transaction for questions. The terminal and web use a single read-only draft while awaiting acknowledgement. After a failure, retrying unchanged text reuses its request ID. Editing starts a new question. This removes the terminal’s separate list of failed question IDs and the need to recover displaced drafts on decision cards. Ordinary notification replies keep their existing recovery behavior. Web validation passed 624 component tests, 8 unit tests and 35 deterministic browser cases, including Ask on a phone viewport. The Priority browser expectations now include unanswered questions already counted in Decisions. The Go catalog refresh also required the missing Work Complete translations and marking the idle-suspend refusal for translation. The full CLI run reproduced [#2166](https://github.com/BrokkAi/mjolnir/issues/2166), which failed three times on the unmodified d78cffc678 archive. The full daemon run matched all 90 discrepancies from #2165.

M4 shipped after the full terminal suite, web tests, translation checks, build, vet, sumcheck and lint passed. The daemon streamed a single card larger than an 8 MiB runtime frame intact. Tests exercised the draft through lost acknowledgements, remounting, retry and editing. The terminal also verified both action labels in a 22-column French pane and sent a question from the visible continuation after scrolling.

## Context and Orientation

Mjolnir is a Go workspace under `go/` with an embedded React/TypeScript web frontend built from `web/` into `go/internal/server/data/web/dist/` (also consumed by the Electron app under `desktop/`, which has no separate copy of decision-card action types). Any new user-facing text in Go must go through `go/internal/l10n` and pass `go -C go/scripts/l10ncheck run . ../..`; any new user-facing text in `web/` must go through `web/src/l10n` (`t(...)`) and pass `npm --prefix web run l10n` with `es`, `fr`, and `pt-BR` catalogs updated in the same commit.

Key repository invariants to respect before editing:

- **Schema and protocol numbering:** At HEAD `9416899dac`, `RelayProtocolVersion` is `121` (`go/internal/core/relay.go:364-365`) and `schemaVersion` is `205` (`workCompleteRevision`, `go/internal/store/database.go:53-54`, compatibility floor `201`). Before starting Milestone 2, 3, or 4, merge `origin/master` and use the **next free number** at implementation time; never renumber or edit an already-applied migration, and never edit `go/internal/store/data/database/baseline.sql` (which is frozen at rev 185).
- **Review capture & override path:** `override_review` (`go/internal/workermcp/subagent_mcp.go:1240-1262`) → `reviewhost.runOverride` (`go/internal/reviewhost/review_host_override_push.go:76-210`) → `captureOverriddenTrees` (`:214-245`) → `client.ReviewerActionCaptureDelta` (`go/internal/client/session.go:59-67`) → `sessionruntime/session_manager_actor.go:3051-3056` → `sessionruntime/worker_client_reviewer.go:29-46` → `core.ReviewerRequestCaptureDelta` (`go/internal/core/relay_protocol.go:3798-3827`) → worker `reviewCapture.captureDelta` (`go/internal/worker/worker_runtime_review_capture.go:73-74,118-172`). After capture succeeds, `runOverride` persists declined findings (`OperationRequestDeclineFindings`), asks the worker to write `refs/mj/overridden/<tree>` or `refs/mj/overridden-stacked/<destination-id>/<tree>`, and finishes with `OperationRequestFinishOverride` (`review_host_operations.go:252-273`).
- **Decision cards & two UI transports:** TUI (`go/internal/tui/decision_cards.go`, `tui/priority_cards.go`) sends decision actions through the HTTP API (`client/http_decisions.go` → `server/server_api_dashboard.go` → `server/server_decisions.go` → `daemon/daemon_decisions.go`), while Web (`web/src/features/notifications/DecisionCardItem.tsx`) sends controller actions (`server/server_actions.go` → `server/server_handlers.go` → `server/server_validation.go` → `daemon/server_runtime_actions.go` → `daemon/daemon_decisions.go`). Both converge on the serialized SQLite writer in `go/internal/store/database_decisions.go`.
- **Sumtype exhaustiveness & lint:** Changes to sum-type switches or action unions must pass `go/scripts/sumcheck` and `(cd go && golangci-lint run ./...)`.

## Milestones

### Milestone 1: Blocked-Reviewer Verdict Classification (`Review blocked:` / `Review incomplete:`)

Update all three reviewer output contracts and `go/internal/review/verdict.go` so blocked/incomplete reviewer replies fail cleanly as `ReviewVerdictFailed` rather than counting as complete findings. Ship as its own reviewed commit on `master`.

### Milestone 2: Dirty-Tree `override_review` via `CaptureScopeOverrideTrees`

Add `CaptureScopeOverrideTrees` on `ReviewerRequestCaptureDelta.Scope` (gated on `RelayOverrideTreesProtocol`), wire `OverrideTreesOnly` through `client` and `sessionruntime`, add `workerreview.CaptureOverrideTree`, and align `override_review` single-call wording. Ship as its own reviewed commit on `master`.

### Milestone 3: Durable `review_runs` Provenance Table + `decision_cards.review_id`

Add the compatible SQLite migration (next free revision, currently `206`) creating `review_runs` and adding nullable `decision_cards.review_id`, wire atomic writes into `deliverReviewVerdictWith`, `OperationRequestFinishOverride` (`saveTurnReviewStateTransaction`), and `ProposeReviewCheckinDecision`, and prove forward migration, crash-retry idempotency, partial-root supersession, and session-delete cascade. Ship as its own reviewed commit on `master`.

### Milestone 4: Clarifying-Question Action (`Ask (keep paused)`) on Open `review_checkin` Cards

Add the compatible SQLite migration (next free revision after Milestone 3, currently `207`) adding nullable `decision_card_appends.user_question`, wire the idempotent `ask-decision-question` controller action and HTTP route across `core`, `store`, `daemon`, `server`, `client`, `cli`, `tui`, `web`, `l10n` catalogs, docs, and rebuilt `web/dist/`, and verify with Go tests, `l10ncheck`, `web` tests, and deterministic Playwright E2E. Ship as its own reviewed commit on `master`.

## Plan of Work

### Milestone 1 Edits (Blocked-Reviewer Verdict Classification)

1. Update all three reviewer output contracts so none contradicts the new sentinel:
   - `go/internal/core/assets/instructions/review_rubric.md` (lines 64–66, right after `No findings.`):

         If your environment prevents inspecting the diff or workspace (for example, shell or Git commands hang or fail), do not emit findings or `No findings.`; instead, make your entire plain-text answer begin on the first line with:

         Review blocked: <concise reason>

   - `go/internal/core/session_instructions.go` (`reviewerInstructions`, lines 205–208): update `"with your plain-text findings, or exactly `No findings.` if there are none."` to `"with your plain-text findings, exactly `No findings.` if there are none, or `Review blocked: <concise reason>` if environment failures prevent inspecting the workspace."`
   - `go/internal/reviewhost/review_host_reviewer_child.go` (`handbackInstruction`, line 23): update `"Return your plain-text findings, or exactly `No findings.` when there are none, as the complete text of a single handback call."` to `"Return your plain-text findings, exactly `No findings.` when there are none, or `Review blocked: <concise reason>` when environment failures prevent inspecting the workspace, as the complete text of a single handback call."`
   - Update `go/internal/workermcp/subagent_mcp_test.go` (lines 569–610) where `ReviewChildOutputContract` is asserted, and regenerate the reviewer and staging goldens (`session-instructions-reviewer.txt`, `staged-session-instructions-{kimi,muse-native,grok}.txt`) via `TZ=UTC MJ_UPDATE_GOLDEN=1`.

2. Update `go/internal/review/verdict.go` (`ReviewOutputVerdict`, lines 14–32):
   - After trimming whitespace and checking empty and `equalIgnoreASCIICase(trimmed, NoFindings)`:
   - Split `trimmed` at the first newline (`firstLine, rest, _ := strings.Cut(trimmed, "\n")`).
   - Normalize `firstLine` for prefix detection ONLY by stripping leading/trailing spaces and optional leading Markdown wrapper characters (`*`, `_`, `` ` ``, `#`, `>`, spaces) and trailing matching `*`/`_`/`` ` `` before the colon—specifically write a small helper `extractBlockedReason(trimmed string) (string, bool)` that checks if the stripped first line begins (ASCII case-insensitive) with `"review blocked:"` or `"review incomplete:"`.
   - When matched (first-line sentinel takes precedence over any partial findings mentioned in the body):
     - Strip the matched prefix and any leftover closing bold/code markers immediately after it (`*`, `_`, `` ` ``, spaces) from the first line, rejoin with trimmed `rest` (preserving multiline detail within `BoundTail(..., SynthesisLimit, "review failure")`), and if the resulting detail is empty return `"the reviewer reported the review was blocked"`.
     - Return `core.ReviewVerdictFailed{Reason: detail}` so `driver.go:569` renders `"Review failed: <detail>"` without duplicating `"Review blocked:"`.
   - Document in a short comment on `ReviewOutputVerdict` that a findings report starting with `- [P1]` and mentioning `"Review blocked:"` later in prose stays `ReviewVerdictFindings`, and that an unformatted trailing admission of failure stays `ReviewVerdictFindings` under this conservative grammar. Also note that `reviewhost/review_host_reviewer_child.go:687-703` leaves `review_reports.handback` nil for failed roles (matching `RoleFailed`, with the reason recorded in the verdict/outcome), and that a clean reviewer paired with a persistently blocked reviewer produces `ReviewVerdictFailed` requiring retry via `request_review` (matching existing child lifecycle failure behavior).

3. Add tests:
   - `go/internal/review/verdict_test.go`: test exact Dec 14 strings from `bb29c838` (`"Review incomplete: every read-only shell command hung..."`) and `c92aac0f` (`"Review blocked: the command environment hangs..."`), `**Review blocked:** ...`, bare `"Review blocked:"` (fails closed with default message), leading `"Review blocked: ..."` followed by a partial `- [P2]` line (still returns `ReviewVerdictFailed` with detail preserved), and a normal findings report beginning with `- [P2] ...` that mentions `"Review blocked:"` in prose (stays `ReviewVerdictFindings`).
   - `go/internal/review/driver_test.go`: test clean + blocked produces `ReviewVerdictFailed` (no duplicate `"Review blocked:"`), and findings + blocked produces `ReviewVerdictFindings` with `ReviewerFailures` populated (`IsComplete() == false`).
   - `go/internal/reviewhost/review_host_tests_group_c_test.go`: test full host verdict delivery on a pre-existing Round 2 chain in both completion orders (clean first then blocked, findings first then blocked), verifying `ReviewChainState.Round` stays `2`, no check-in arms, and `override_review` is unavailable.

### Milestone 2 Edits (Dirty-Tree `override_review` via `CaptureScopeOverrideTrees`)

1. `go/internal/core/relay.go` (lines 364–365): check `origin/master` for the current `RelayProtocolVersion`, add `const RelayOverrideTreesProtocol uint32 = <next free version>` (currently `122`), and advance `const RelayProtocolVersion uint32 = RelayOverrideTreesProtocol`.
2. `go/internal/core/relay_protocol.go`:
   - Line 911: add `const CaptureScopeOverrideTrees CaptureScope = "override_trees"` right beside `CaptureScopePushableCommits`.
   - Line 1282 (`RelayRequestMinimumProtocol`, `case ReviewerRequestCaptureDelta:`): check `reviewer.Scope == CaptureScopeOverrideTrees` **FIRST** (before `ChainHeads`, `DefaultBase`, `Repositories`, and `CaptureScopePushableCommits`) and return `RelayOverrideTreesProtocol`! (Note: `capture_delta` decodes with plain `json.Unmarshal` and old workers ignore `Scope` at `worker_runtime_review_capture.go:73-74`, so capability gating in `RelayRequestMinimumProtocol` + `worker_client_exchange.go:344-361` + explicit sender gating prevents ever sending `"override_trees"` to `< RelayOverrideTreesProtocol`.)
   - Update `go/internal/core/relay_protocol_test.go:1288-1290` current-version assertion while keeping earlier boundary tests intact, and add round-trip + protocol-boundary tests matching `:837,894` (verifying `CaptureScopeOverrideTrees` requires `122`, fails at `121`, works with combined `Repositories`, and preserves missing-scope defaulting to `CaptureScopePushableCommits`).
3. `go/internal/client/session.go` (lines 59–67): add `OverrideTreesOnly bool` (`json:"override_trees_only,omitempty" serde:"default"`) to `ReviewerActionCaptureDelta`.
4. `go/internal/sessionruntime/session_manager_actor.go` (lines 3051–3056) and `go/internal/sessionruntime/worker_client_reviewer.go` (lines 29–46):
   - Pass `action.OverrideTreesOnly` (or pass `scope core.CaptureScope` derived from `action.OverrideTreesOnly`: `CaptureScopeOverrideTrees` when true, `CaptureScopePushableCommits` when false) from `session_manager_actor.go` into `RelayClient.CaptureReviewDelta`, setting `Scope` on `core.ReviewerRequestCaptureDelta` and verifying `c.protocolVersion >= core.RelayOverrideTreesProtocol` when `CaptureScopeOverrideTrees` is requested.
5. `go/internal/workerreview/capture.go`:
   - Add a focused helper `CaptureOverrideTree(runner checkpoint.GitCommandRunner, root string) (headCommit string, currentTree string, err error)` that runs ONLY `resolveHead(runner, root)` (returning `PushCaptureRefusalNoHead{}` on unborn HEAD) followed by `treeOf(runner, root, *resolved)` on that exact resolved commit ID (never reading `HEAD` twice!). Does NOT run `git status`, `ReviewStartHead`, `mergeBase`, `defaultBranch`, `merge-tree`, or `git diff`.
6. `go/internal/worker/worker_runtime_review_capture.go` (lines 73–74, 118–173):
   - Pass `request.Scope` into `c.captureDelta(ctx, request.Scope, request.Repositories, request.DefaultBase, request.ChainHeads)`.
   - Keep existing `c.Operation.Lock()`, `reviewerAdmissionAcquire`, `DiscoverRepositories`, and `scopedRepositories` (so linked worktrees and scope validation stay identical).
   - Inside the `for _, root := range repositories` loop, when `scope == core.CaptureScopeOverrideTrees`, call `workerreview.CaptureOverrideTree(git, root)` and append `core.RepoDelta{Root: root, HeadCommit: &head, CurrentTree: tree}` directly, skipping `LinkedWorktreeStart`, `ReviewStartHead`, `CapturePushableCommitsWithMode`, and `CommitLandedOnRemoteDefault`.
7. `go/internal/reviewhost/review_host_override_push.go` (lines 214–245):
   - In `captureOverriddenTrees`: when `protocol >= core.RelayOverrideTreesProtocol`, send `client.ReviewerActionCaptureDelta{Repositories: repositories, OverrideTreesOnly: true}` (leaving `DefaultBase: false`). When `protocol < core.RelayOverrideTreesProtocol`, preserve the exact existing request (`OverrideTreesOnly: false` and existing `DefaultBase` computation) so older workers stay untouched until idle replacement.
   - Keep the existing validation of `deltas` (nonempty, exact root set, no duplicates, `findings.Trees[delta.Root][0] == delta.CurrentTree`) and same-tree amend `headCommits` recording unchanged.
8. Align single-call `override_review` wording in `go/internal/workermcp/subagent_mcp.go:1241` and `go/internal/core/mailbox.go:1009` (clarifying: call `override_review` once with all findings you will not fix, before committing any changed tree; refresh `go/internal/core/testdata/mailbox/mailbox-events.txt` and `go/internal/reviewhost/testdata/tests/golden/asynchronous-review-results.txt` if `:1009` text changes).
9. Add tests:
   - `go/internal/workerreview/capture_test.go`: verify `CaptureOverrideTree` returns the exact same `headCommit` and `currentTree` as a clean `CapturePushableCommits` even when tracked files have both staged index edits and unstaged working-tree edits, and fails closed on an unborn branch.
   - `go/internal/worker/worker_runtime_review_capture_test.go`: extend `:567` for protocol 121 vs 122, and add tests proving `CaptureScopeOverrideTrees` succeeds with staged+unstaged edits, same-tree commit amend, and linked worktrees, and leaves `CaptureScopePushableCommits` refusing dirty tracked paths.
   - `go/internal/reviewhost/review_host_tests_group_c_test.go`: verify (a) `override_review` succeeds on a protocol-122 worker with dirty tracked files when `HEAD^{tree}` matches the reviewed tree, writing `refs/mj/overridden/<tree>` (and `refs/mj/overridden-stacked/<destination-id>/<tree>` for stacked verdicts); (b) on a separate still-pending findings verdict where a new commit changed `HEAD^{tree}` (or one of two roots changed), `override_review` refuses with `"HEAD changed since the last verdict; call request_review"`; (c) on a protocol-121 worker, `OverrideTreesOnly` is NOT sent; and (d) in `workerreview/hook_test.go`, pushing a new non-exempt code commit `C2` (`T2 != T1`) after overriding `C1` (`T1`) is still blocked by the pre-push hook.

### Milestone 3 Edits (Durable `review_runs` Provenance + `decision_cards.review_id`)

1. `go/internal/store/database.go` (lines 53–54): check `origin/master` for the latest revision constant, add `const reviewRunsRevision int64 = <previous> + 1` (currently `workCompleteRevision + 1`, i.e., `206`), and set `const schemaVersion int64 = reviewRunsRevision`.
2. `go/internal/store/database_schema.go` (right after the `workCompleteRevision` block, before the `schema_migrations` ledger check; do NOT edit `baseline.sql`, do NOT bump `minimum_compatible_version`):
   - Add an immediate-transaction migration `if version < reviewRunsRevision` executing:

         CREATE TABLE IF NOT EXISTS review_runs (
             parent_session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
             review_id TEXT NOT NULL,
             root TEXT NOT NULL,
             chain_round INTEGER NOT NULL DEFAULT 0,
             base_commit TEXT,
             head_commit TEXT,
             previous_head TEXT,
             current_tree TEXT,
             stacked TEXT,
             changed_files INTEGER NOT NULL DEFAULT 0,
             changed_lines INTEGER NOT NULL DEFAULT 0,
             verdict TEXT NOT NULL,
             complete INTEGER NOT NULL CHECK(complete IN (0, 1)),
             checkin_armed INTEGER NOT NULL DEFAULT 0 CHECK(checkin_armed IN (0, 1)),
             override_count INTEGER NOT NULL DEFAULT 0,
             overridden_at_ms INTEGER,
             finished_at_ms INTEGER NOT NULL,
             PRIMARY KEY (parent_session_id, review_id, root)
         ) STRICT;
         CREATE INDEX IF NOT EXISTS review_runs_finished_at_ms ON review_runs(finished_at_ms);
         ALTER TABLE decision_cards ADD COLUMN review_id TEXT;
         INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
         PRAGMA user_version=%[1]d;

   - Note: `chain_round` uses the exact same definition as `loggedRounds` in `review_host_resolve.go:245-254` (complete findings = post-increment round, recorded clean = pre-reset round + 1, failed/incomplete = unchanged current round, possibly `0`). `override_count` is the number of declined entries in the single successful `override_review` call, stored on each covered root row (do not sum across roots as distinct findings). `review_runs` rows cascade-delete when the parent session is deleted (matching `review_reports`). Reviews cancelled before capture or failing without captured roots produce no `review_runs` row.

3. `go/internal/core/review_verdict.go` (or `go/internal/core/storage.go`): define two plain transport structs shared between `reviewhost`, `daemon`, and `store`:
   - `ReviewRunRecord` (all per-root fields except `OverrideCount`/`OverriddenAtMs`; `CheckinArmed` and `FinishedAtMs` finalized inside `deliverReviewVerdictWith`).
   - `ReviewRunOverrideUpdate` (`ReviewID string`, `Roots []string`, `OverrideCount int`).

4. Delivery seam (`reviewhost` → `daemon` → `store`):
   - In `go/internal/reviewhost/review_host_resolve.go` (lines 184–275): using `snap := slot.Driver.Snapshot()`, `approval.Verdict`, `loggedRounds`, and `stackedByRoot(snap.Deltas)` (BEFORE `AdvanceReviewBases`), build `runs := make([]core.ReviewRunRecord, 0, len(snap.Deltas))` covering every captured root (`BaseCommit`, `HeadCommit`, `PreviousHead` from `snap.Seed.PreviousHeads[delta.Root]`, `CurrentTree`, `Stacked`, `ChangedFiles: len(delta.Files)`, `ChangedLines: delta.ChangedLines`, `Verdict: reviewVerdictLabel(verdict)`, `Complete: verdict.IsComplete()`, `ChainRound: uint32(loggedRounds[delta.Root])`). Carry `Runs: runs` on `DeliveryCommit` (`review_host_events.go:698-710`).
   - Thread `commit.Runs` through `PersistenceRequestDeliver` (`review_host_resolve.go:452-458`, `review_host_events.go:1429-1439`) and `daemon/review_host_controller_environment.go:433-443` (plus its test fakes) into `store.DeliverReviewVerdict` (`store/database_review_delivery.go:83-187`).
   - Inside `deliverReviewVerdictWith`, right after the verdict-event loop resolves final `updated.ReviewChains` and `result.chains` (line 180, alongside `closeTurnReviewStateWith`, before `tx.Commit()`), set `finishedAtMs := core.EpochMillis()`, compute `checkinArmed := updated.ReviewChains[run.Root].IsArmed() || result.chains[run.Root].CheckinTarget != nil` for each run, and insert each row via `recordReviewRunsWith(tx, sessionID, runs, finishedAtMs)` using `INSERT INTO review_runs(...) VALUES (...) ON CONFLICT(parent_session_id, review_id, root) DO NOTHING` so delivery retries never overwrite original facts or override columns.

5. Override seam (`reviewhost` → `daemon` → `store`):
   - In `go/internal/reviewhost/review_host_override_push.go` (line 182), pass `OperationRequestFinishOverride{OverrideCount: len(overrides)}` (NOT on `OperationRequestDeclineFindings`, which runs before the worker ref write!).
   - In `go/internal/reviewhost/review_host_operations.go` (lines 252–273), when `position >= 0` retires `retired := owner.Part.PushFindings[position]`, capture `overrideUpdate := &core.ReviewRunOverrideUpdate{ReviewID: retired.ReviewID, Roots: sortedRoots(retired.Trees), OverrideCount: request.OverrideCount}` and pass it through `s.savedWithOverride("push review override state", sessionID, overrideUpdate)` → `PersistenceRequestSaveState` (`review_host_state.go:438-455`, `review_host_events.go:632-637,1385-1399`) → `daemon/review_host_controller_environment.go:373-375` → `store.SaveTurnReviewStateWithOverride` / `saveTurnReviewStateTransaction` (`store/database_turn_reviews.go:308-330`).
   - Inside `saveTurnReviewStateTransaction`, when `overrideUpdate != nil`, run `UPDATE review_runs SET override_count = ?1, overridden_at_ms = ?2 WHERE parent_session_id = ?3 AND review_id = ?4 AND root = ?5 AND overridden_at_ms IS NULL` for each root in `overrideUpdate.Roots`. Zero affected rows (for a review delivered before `reviewRunsRevision`) succeeds without error and never fabricates a partial row.

6. Check-in card `review_id` linkage (`store/database_decisions.go`):
   - In `proposeDecisionWithGate` (`store/database_decisions.go:213-220`), when `checkin` is true and `state != nil`, read `var reviewID any` from `state.ReviewChains[root].LastCountedReviewID` (nil if absent) and include `review_id` in the `INSERT INTO decision_cards(...)` column list. Also scan `COALESCE(review_id, '')` into `DecisionCard.ReviewID string` (`json:"review_id,omitempty"`) in `readDecision` (`:63`) and `loadOpenDecisionCardsWith`.

7. Add tests:
   - `go/internal/store/database_schema_test.go`: follow `TestDescendantInterruptsForwardMigration` (`:5560-5595`) to test rev-205 → rev-206 forward migration (dropping `review_runs` and rewinding `user_version` / `schema_migrations`, verifying table/index/column creation, floor preserved at `201`, baseline+ladder equality, rollback/reopen, and `ON DELETE CASCADE` when parent session is deleted).
   - `go/internal/store/database_tests_part11_test.go` and `go/internal/reviewhost/review_host_tests_group_c_test.go`: verify multi-root delivery write, delivery retry idempotency (`ON CONFLICT DO NOTHING`), `OperationRequestDeclineFindings` failure before ref write leaves `override_count = 0` and `overridden_at_ms IS NULL`, injected save failure before `OperationRequestFinishOverride` followed by retry commits exact `override_count` once (`SET`, never double-incremented), partial-root supersession updates only remaining overridden roots, pre-migration missing `review_runs` row does not fail override, and `ProposeReviewCheckinDecision` (including withdraw + re-propose) populates `decision_cards.review_id`.

### Milestone 4 Edits (Clarifying Questions `Ask (keep paused)` on Open `review_checkin` Cards)

1. Schema migration (`go/internal/store/database.go` and `go/internal/store/database_schema.go`):
   - Add `const decisionCardQuestionsRevision int64 = reviewRunsRevision + 1` (next free revision after Milestone 3, currently `207`; do NOT edit `baseline.sql`, do NOT bump `minimum_compatible_version`).
   - Add an immediate-transaction migration `if version < decisionCardQuestionsRevision`:

         ALTER TABLE decision_card_appends ADD COLUMN user_question TEXT;
         INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
         PRAGMA user_version=%[1]d;

2. Core types & mailbox event (`go/internal/core/decision.go`):
   - Add `DecisionUserQuestion` (`Question string`, `AskedAtMs int64`, JSON `question`, `asked_at_ms`) and `UserQuestions []DecisionUserQuestion` (`json:"user_questions,omitempty"`) on `DecisionCard` (`:110-134`).
   - Add `FormatDecisionQuestionMailboxText(c DecisionCard, question string) string` (reusing `quote()` from `:383-397` to quote `c.DecisionID` and `c.Headline` safely, stating clearly: the user asked a clarifying question on open review check-in card `<id>`, this question grants no approval and any active review pause remains paused, answer on this card via `append_decision_context` while it remains open, or call `withdraw_decision` followed by `propose_decision(review_checkin: true)` only if options genuinely change and the card is still open, and a later answer or withdrawal supersedes this question).
   - Add `DecisionQuestionMailboxEvent(c DecisionCard, appendSeq int64, question string, askedAtMs int64) MailboxEvent` with `Key: fmt.Sprintf("decision-question:%s:%d", c.DecisionID, appendSeq)`, `Source: "decision-question"` (NOT `"decision"`, so `IsDecisionResponse()` stays `false` and `client/transcript.go` + `reviewhost/review_host_reviewer.go` never misclassify it as a terminal decision receipt!), `Wake: true`, `Body: MailboxEventBodySessionMessage{From: Sender{Type: SenderUser}, Text: FormatDecisionQuestionMailboxText(c, question)}`.
   - Add `ValidateDecisionQuestion(c DecisionCard, question string, appendSeq int64, askedAtMs int64) (MailboxEvent, error)` validating non-blank trimmed text within existing note/mailbox limits and returning `InvalidDecisionResponse` on bad input.

3. Store (`go/internal/store/database_decisions.go`):
   - Extend `readDecision` (`:77-99`) and `loadOpenDecisionCardsWith` to select `created_at_ms,evidence_json,context_qa_json,COALESCE(user_question,'')` from `decision_card_appends`, appending non-empty `user_question` entries to `c.UserQuestions` in `append_seq` order and advancing `c.UpdatedAtMs`.
   - Add `AskDecisionQuestion(in AskDecisionQuestionInput) (AskDecisionQuestionOutcome, error)` on `submitDatabaseWrite("ask decision question", ...)` using `decisionTx`:
     - Validate `strings.TrimSpace(in.RequestID) != ""` and trimmed `in.Question != ""`.
     - Namespace stored append key as `storedReqID := "ask:" + strings.TrimSpace(in.RequestID)` so agent `append_decision_context` request IDs can never collide with user asks.
     - Read card with `readDecision(tx, in.SessionID, in.DecisionID)` (missing -> `sql.ErrNoRows` -> HTTP 404).
     - Check existing append `(decision_id, storedReqID)`: if found with identical `user_question`, return `AskDecisionQuestionOutcome{Card: c, Duplicate: true}` (even if the card later resolved!); if found with different `user_question`, return `DecisionConflictError{c}` (HTTP 409).
     - Require `c.Status == core.DecisionCardStatusOpen` (else `DecisionConflictError{c}`), `c.IsReviewCheckin()` (else `core.InvalidDecisionResponse("clarifying questions are only supported on review check-in cards")`), and unarchived session (else `core.RefusalPreconditionf("target session is archived and cannot receive messages")`).
     - Allocate `nextSeq` inside the transaction (`SELECT COALESCE(MAX(append_seq), 0) + 1 FROM decision_card_appends WHERE decision_id=?1`).
     - Construct and encode the question event, verifying the mailbox payload budget. No size limit applies to the accumulated decision card.
     - Insert into `decision_card_appends(decision_id, request_id, session_id, created_at_ms, append_seq, evidence_json, context_qa_json, user_question)` with `'[]', '[]', trimmedQuestion`, verify `RowsAffected() == 1` (else roll back), call `stampDecisionChange(tx, in.DecisionID)`, and call `EnqueueMailboxEventWith(tx, event.Key, in.SessionID, string(encoded), true, false)` (rolling back on error/refusal).
     - Never modify `decision_cards.status` and never touch `turn_review_state`!
     - After commit of a non-duplicate ask, call `NotifyMailboxTargetChanged(in.SessionID)`.

4. Daemon, HTTP API, Controller Action, Client, and CLI wiring:
   - `go/internal/daemon/daemon_decisions.go`: add `AskDecisionQuestion(ctx, in)` taking `core.UpgradeActivityUnlessDraining("decision card question")`, calling `store.AskDecisionQuestion(in)`, and triggering live feed publication on non-duplicate commit (NO `reviewHost` round-trip!).
   - `go/internal/daemon/server_runtime_api.go:101`, `daemon/server_runtime_actions.go:301`, `daemon/server_runtime_support.go:75`: wire `AskDecisionQuestion` alongside `RespondDecision`.
   - `go/internal/server/server_decisions.go`, `server/server_api_dashboard.go:67,114`, `server/server_actions.go:80,225,613`, `server/server_handlers.go:951-956`, `server/server_validation.go:807`:
     - Add HTTP route `POST /api/v1/sessions/{session_id}/decisions/{decision_id}/ask` accepting `{request_id, question}` and returning `200 {card, duplicate}` (mapping `InvalidDecisionResponse` / blank input → 400, `sql.ErrNoRows` → 404, `DecisionConflictError` / archived precondition → 409, matching `server_decisions.go:41-64`).
     - Add controller action `{action: "ask-decision-question", session_id, decision_id, request_id, question}`.
     - Update backend test fakes (`server/server_decisions_test.go:28-95`, `server/server_api_terminal_operations_test_profile_backend_test.go:469`).
   - `go/internal/client/http_decisions.go:21-30`, `go/internal/cli/dashboard_actions.go:969`, `go/internal/cli/dashboard_decisions.go:25-69`: mirror `RespondDecision` for `AskDecisionQuestion`.

5. Terminal UI (`go/internal/tui/`):
   - `go/internal/tui/lib.go:317-321,943`, `go/internal/tui/decision_cards.go:354-487,674-702,864-904`, `go/internal/tui/priority_cards.go:208-264`:
     - Hold a stable client-generated `request_id` per pending ask draft (generated when submitting if unset, reused on retry until the draft text changes or the ask succeeds).
     - On open `review_checkin` cards: render `"You asked"` history when `len(card.UserQuestions) > 0` (no sticky unlinked "waiting for clarification" badge); label the existing note-submit action as **Steer & resume** (keeping `Enter` on an unselected draft as steer with explicit footer hint, and `Enter` on a chosen option confirming the option); add a distinct **Ask (keep paused)** focusable/clickable button and priority-only shortcut `Alt+k` (verified unused: `Alt+a` switches tabs, `Alt+q`/`Alt+Enter` belong to context/draft restore) that ignores option highlight and sends only the Quick Reply draft.
     - **Critical flight handling:** on Ask success, clear the Ask in-flight state and clear ONLY the unchanged submitted draft—do NOT route Ask through `DecisionResponseFinished`'s "mark done until feed drops the card" branch, because the card stays open! On Ask failure, preserve the user's draft and surface the error. Keep suspended cards disabled.
     - Regenerate affected TUI goldens (`go/internal/tui/testdata/tests/golden/decision-cards.txt`, `priority-viewport.txt`, and any narrow-width/dashboard goldens) and update `go/internal/l10n/catalogs/{source,es,fr,pt-BR}.json`.

6. Web UI (`web/`) and docs:
   - `web/src/api/types.ts` (`:941,1999`): add `DecisionUserQuestion`, `user_questions?: DecisionUserQuestion[]` on `DecisionCard`, and `{ action: 'ask-decision-question'; session_id: string; decision_id: string; request_id: string; question: string }` on the action union.
   - `web/src/features/notifications/DecisionCardItem.tsx` (`:26-40,60-76`): on open `review_checkin` cards, render `"You asked"` entries when `card.user_questions?.length` is nonzero; hold a draft-scoped `request_id` (reused on retry until draft changes or ask succeeds); render two localized buttons beside Quick Reply: **Ask (keep paused)** with explicit `type="button"` (never triggers form submit) and **Steer & resume** (`type="submit"`, keeping `Enter` explicitly labeled as steer); share pending/error guard; clear draft only on success; leave ordinary non-check-in cards with the single **Send** button unchanged.
   - Update `web/src/l10n/catalogs/{source,es,fr,pt-BR}.json`, rebuild embedded assets (`npm --prefix web run build` -> `go/internal/server/data/web/dist/`), and update `docs/src/content/docs/{,es/,fr/,pt-br/}{turn-review,notifications}.md` to document dirty-tree `override_review` semantics and **Ask (keep paused)** vs **Steer & resume** on check-in cards.

7. Add tests:
   - `go/internal/store/database_decisions_test.go`: test both serialization orders (respond/withdraw wins -> ask returns conflict with no append/mail; ask wins -> card stays open, subsequent `append_decision_context` succeeds with unique `append_seq`, subsequent `RespondReviewCheckinDecision` unlocks only the matched gate), same-ID duplicate retry even after card resolution, same-ID mismatched-text conflict, mailbox failure rollback, non-checkin card refusal, archived refusal, and schema rev-206 → rev-207 forward migration in `database_schema_test.go`.
   - `go/internal/daemon/daemon_decisions_test.go`, `go/internal/server/server_decisions_test.go`, `go/internal/reviewhost/review_host_checkin_test.go`: test HTTP route + controller action status codes (200/400/404/409), verify `TurnReviewState.IsArmed()` stays `true` and `request_review`/`override_review` stay refused after Ask, and verify `reviewhost.SeedFromSession` ignores `Source: "decision-question"`.
   - `go/internal/tui/decision_cards_test.go` and `web/src/features/notifications/__tests__/decisions.test.tsx`: verify **Ask (keep paused)** clears its flight and unchanged draft while keeping the card interactive for subsequent steer or ask, locks the editor during delivery and preserves the submitted text on error, respects disabled suspended state, and verifies `Steer & resume` still resolves in one step.

## Concrete Steps

All commands run from the repository root (every milestone is validated, committed, reviewed via `request_review`, and pushed independently before starting the next):

1. Milestone 1 validation (after merging `origin/master` with Slice 1):

       go/scripts/go-dev test -count=1 ./internal/review/...
       go/scripts/go-dev test -count=1 ./internal/workermcp/... -run 'TestReview|TestHandback'
       TZ=UTC MJ_UPDATE_GOLDEN=1 go/scripts/go-dev test -count=1 ./internal/worker/... -run 'TestGoldenSessionInstructionsByDurableRole'
       go/scripts/go-dev test -count=1 ./internal/worker/... -run 'TestGoldenSessionInstructionsByDurableRole'
       TZ=UTC MJ_UPDATE_GOLDEN=1 go/scripts/go-dev test -count=1 ./internal/workerstaging/... -run 'TestGoldenSessionInstructionsAreAppendedOnceToEachFreshNativeStage'
       go/scripts/go-dev test -count=1 ./internal/workerstaging/... -run 'TestGoldenSessionInstructionsAreAppendedOnceToEachFreshNativeStage'
       go/scripts/go-dev test -count=1 ./internal/reviewhost/...
       go/scripts/go-dev vet ./...
       (cd go && golangci-lint run ./...)

2. Milestone 2 validation:

       go/scripts/go-dev test -count=1 ./internal/core/... -run 'TestStackedReviewFieldsGateProtocolAndRoundTrip|TestReviewLandingFieldsGateProtocolAndRoundTrip|TestRetireFinishedKeysProtocolBoundary|TestOverrideTrees'
       go/scripts/go-dev test -count=1 ./internal/workerreview/...
       go/scripts/go-dev test -count=1 ./internal/worker/... -run 'Test.*PushCapture|Test.*Override|TestAReviewCaptureNeedsTheProtocolThatIntroducedIt|TestScopedPushCapture'
       go/scripts/go-dev test -count=1 ./internal/sessionruntime/... ./internal/client/... ./internal/reviewhost/...
       go/scripts/sumcheck
       go/scripts/go-dev vet ./...
       (cd go && golangci-lint run ./...)

3. Milestone 3 validation:

       go/scripts/go-dev test -count=1 ./internal/store/... -run 'TestDescendantInterruptsForwardMigration|TestReviewRuns|Test.*Review|Test.*Decision'
       go/scripts/go-dev test -count=1 ./internal/reviewhost/... ./internal/daemon/...
       go/scripts/sumcheck
       go/scripts/go-dev vet ./...
       (cd go && golangci-lint run ./...)

4. Milestone 4 validation (including l10n, web bundle, and deterministic Playwright E2E):

       go -C go/scripts/l10ncheck run . -update ../..
       go -C go/scripts/l10ncheck run . ../..
       npm --prefix web run l10n -- --update
       npm --prefix web run l10n
       npm --prefix web run typecheck
       npm --prefix web test
       npm --prefix web run build
       (cd tests/e2e/web && node --test *.unit.test.mjs && npx playwright test --project deterministic)
       go/scripts/build.sh
       go/scripts/sumcheck
       go/scripts/go-dev vet ./...
       (cd go && golangci-lint run ./...)
       go/scripts/go-dev test -count=1 ./internal/core/... ./internal/store/... ./internal/daemon/... ./internal/server/... ./internal/client/... ./internal/cli/... ./internal/tui/... ./internal/reviewhost/... ./internal/l10n/...
       gofmt -l go/internal
       git diff --check

Expected output: every test suite prints `ok` / passes, `l10ncheck`, `sumcheck`, `vet`, `golangci-lint`, `gofmt -l`, and `git diff --check` exit `0` with no issues. Do not run `scripts/install.sh`.

## Validation and Acceptance

Acceptance is proven independently at each milestone:

1. **Milestone 1 (Blocked reviewer verdict):** Feeding verbatim Dec 14 strings (`bb29c838` and `c92aac0f`), `**Review blocked:** ...`, and leading `Review blocked:` with a partial `- [P2]` line returns `ReviewVerdictFailed` with the redundant prefix stripped; feeding a findings report that mentions `"Review blocked:"` later in prose stays `ReviewVerdictFindings`; full `reviewhost` delivery on a Round 2 chain keeps `Round == 2` and leaves check-in unarmed in both completion orders.
2. **Milestone 2 (Dirty-tree `override_review`):** With a reviewed findings commit `C1` (tree `T1`), modifying tracked files (both staged and unstaged) without committing and calling `override_review` succeeds on a protocol-122 worker and writes `refs/mj/overridden/<T1>` (or `refs/mj/overridden-stacked/<dest>/<T1>`) while running only `resolveHead` + `treeOf(head)`. Pushing a later non-exempt commit `C2` (`T2 != T1`) is still blocked by the pre-push hook, and calling `override_review` on a separate pending verdict after committing `C2` (`T2 != T1`) refuses with `"HEAD changed since the last verdict; call request_review"`. Older workers (`<= 121`) never receive `CaptureScopeOverrideTrees`.
3. **Milestone 3 (Durable `review_runs` + `decision_cards.review_id`):** Completing a two-root review, opening/withdrawing/re-proposing a check-in card, and completing an override records exact `review_runs` rows (`chain_round`, `base_commit`, `head_commit`, `previous_head`, `current_tree`, `stacked`, `changed_files`, `changed_lines`, `verdict`, `complete`, `checkin_armed`, `override_count`, `overridden_at_ms`, `finished_at_ms`) and populates `decision_cards.review_id` for both cards; injected failure before `OperationRequestFinishOverride` followed by retry leaves exact `override_count` (never doubled); pre-migration zero-row override succeeds; deleting the parent session cascades `review_runs` rows cleanly.
4. **Milestone 4 (`Ask (keep paused)`):** Submitting **Ask (keep paused)** on a paused Round 3 `review_checkin` card keeps `status == 'open'`, keeps `TurnReviewState.IsArmed() == true` (`request_review` and `override_review` remain refused), records `user_question` on `decision_card_appends` visible as `"You asked"` in TUI and Web across refresh, deduplicates retries with the same `request_id` even after later resolution, enqueues a `Source: "decision-question"` wake event ignored by `IsDecisionResponse()` and reviewer seeding, clears the TUI/Web Ask flight and unchanged draft without dismissing the card, permits `append_decision_context`, and allows a subsequent option click or **Steer & resume** (`note`) to unlock the gate.

## Idempotence and Recovery

- Milestone 1 is stateless parsing plus prompt/golden updates; rolling back is a single `git revert`.
- Milestone 2 gates `CaptureScopeOverrideTrees` behind `RelayOverrideTreesProtocol`; older workers (`<= 121`) continue unchanged until idle replacement.
- Milestone 3's SQLite migration uses `CREATE TABLE IF NOT EXISTS`, `CREATE INDEX IF NOT EXISTS`, and a nullable `ALTER TABLE decision_cards ADD COLUMN review_id TEXT` without bumping `minimum_compatible_version`; `review_runs` inserts use `ON CONFLICT DO NOTHING` and override updates use idempotent `SET ... WHERE overridden_at_ms IS NULL`. Because SQLite schema migrations are forward-only (never edit an applied revision or downgrade a store), recovery from a bad binary is fixing forward rather than rolling back a migrated store to an older daemon.
- Milestone 4's SQLite migration adds nullable `decision_card_appends.user_question` without bumping `minimum_compatible_version` (older daemons read explicit columns and ignore the new column cleanly), and `ask-decision-question` is strictly additive alongside `respond-decision`.

## Artifacts and Notes

Direct live evidence motivating each milestone:

    Milestone 1 (blocked reviewers classified as complete findings, Dec 14, session 68dca3b0):
      review-group-bb29c838b44ad2067eefc7c1a94e879d (reviewer-2):
        "Review incomplete: every read-only shell command hung without output,
         including `pwd` in `/tmp`, so I could not inspect the diff or verify findings."
      review-group-c92aac0fdc27cb0109350087381ba90e (reviewer-2):
        "Review blocked: the command environment hangs without output even for `pwd`
         in `/tmp`, so I could not inspect the diff or assess findings."

    Milestone 2 (dirty-tree override refusal, Dec 14 23:58:03Z, session 5216bc8f):
      mj-daemon-20261214T230542.070Z-2802834.log:
        override_review refused: relay 3.5.0 could not perform reviewer_capture_delta:
        relay rejected request (InvalidState): commit or stash these tracked changes first:
        (16 tracked paths)

    Milestone 4 (note-only question unlocking review gate, Dec 14, session 68dca3b0):
      dec_fa2441a974b8a65183359885ce34a477 (Round 3):
        User note: 'is this some kind of auto-suspend-everything-when-removing-a-workspace?
                    if not what is "workspace close"'
        Result: card closed as answered and review gate unlocked without option authorization
        (session 68dca3b0 msgs 7806-7819).

## Interfaces and Dependencies

Milestone 2 (`go/internal/core/relay.go`, `go/internal/core/relay_protocol.go`, `go/internal/client/session.go`, `go/internal/workerreview/capture.go`):

    // Next free protocol version at implementation time (122 at d6eb2877f8).
    const RelayOverrideTreesProtocol uint32 = 122
    const RelayProtocolVersion uint32 = RelayOverrideTreesProtocol

    const CaptureScopeOverrideTrees CaptureScope = "override_trees"

    // On client.ReviewerActionCaptureDelta:
    OverrideTreesOnly bool `json:"override_trees_only,omitempty" serde:"default"`

    // In go/internal/workerreview/capture.go:
    func CaptureOverrideTree(
        runner checkpoint.GitCommandRunner,
        root string,
    ) (headCommit string, currentTree string, err error)

Milestone 3 (`go/internal/core/review_verdict.go` and `go/internal/store/database_turn_reviews.go`):

    type ReviewRunRecord struct {
        ReviewID     string
        Root         string
        ChainRound   uint32
        BaseCommit   *string
        HeadCommit   *string
        PreviousHead *string
        CurrentTree  *string
        Stacked      *string
        ChangedFiles int
        ChangedLines int
        Verdict      string
        Complete     bool
        CheckinArmed bool
    }

    type ReviewRunOverrideUpdate struct {
        ReviewID      string
        Roots         []string
        OverrideCount int
    }

Milestone 4 (`go/internal/core/decision.go`, `go/internal/store/database_decisions.go`, `web/src/api/types.ts`):

    type DecisionUserQuestion struct {
        Question  string `json:"question"`
        AskedAtMs int64  `json:"asked_at_ms"`
    }

    // On core.DecisionCard:
    ReviewID      string                 `json:"review_id,omitempty"`
    UserQuestions []DecisionUserQuestion `json:"user_questions,omitempty"`

    type AskDecisionQuestionInput struct {
        SessionID  string
        DecisionID string
        RequestID  string
        Question   string
    }

    type AskDecisionQuestionOutcome struct {
        Card      core.DecisionCard
        Duplicate bool
    }

    func AskDecisionQuestion(in AskDecisionQuestionInput) (AskDecisionQuestionOutcome, error)

    // HTTP route (TUI/CLI):
    //   POST /api/v1/sessions/{session_id}/decisions/{decision_id}/ask
    //   Request:  { "request_id": "...", "question": "..." }
    //   Response: { "card": DecisionCard, "duplicate": bool }
    // Controller action (Web):
    //   { action: 'ask-decision-question', session_id, decision_id, request_id, question }

## Revision Note (2026-12-15, post two-oracle review)

Revised after independent code verification by two oracles (`gpt-6.3-astra` and `fable`) at HEAD `d6eb2877f8`:
- Split delivery into four small, independently reviewed commits in clean dependency order (M1 blocked reviewer → M2 dirty-tree override → M3 durable `review_runs` + `decision_cards.review_id` → M4 `Ask (keep paused)`).
- Milestone 1 (blocked reviewer): updated all three reviewer output contracts (`review_rubric.md`, `reviewerInstructions`, `handbackInstruction`), gave leading `Review blocked:` / `Review incomplete:` precedence over partial findings, added optional leading Markdown wrapper stripping, and stripped the redundant prefix from `Reason` so `driver.go` does not emit `"Review failed: Review blocked: ..."`.
- Milestone 2 (dirty-tree override): replaced `AllowDirtyTracked` with `CaptureScopeOverrideTrees` on the existing `ReviewerRequestCaptureDelta.Scope` field (checked first in `RelayRequestMinimumProtocol`), added missing `sessionruntime/session_manager_actor.go` and `sessionruntime/worker_client_reviewer.go` wiring, replaced full `CapturePushableCommits` with `CaptureOverrideTree` (`resolveHead` + `treeOf`), corrected the wire-decoding rationale and actual ref names (`refs/mj/overridden/<tree>`), aligned single-call `override_review` wording, and fixed the changed-HEAD acceptance test to use a separate pending verdict.
- Milestone 3 (`review_runs`): removed the erroneous `baseline.sql` edit (baseline is frozen at rev 185), replaced unusable `checkin_decision_id` with nullable `decision_cards.review_id`, switched timestamps to `*_at_ms INTEGER`, added `complete`, `stacked`, and `current_tree`, settled exact delivery (`DeliveryCommit` → `deliverReviewVerdictWith`, `ON CONFLICT DO NOTHING`) and override (`OperationRequestFinishOverride` → `saveTurnReviewStateTransaction`, idempotent `SET ... WHERE overridden_at_ms IS NULL`) transaction seams, and noted checking the next free revision at implementation time.
- Milestone 4 (`Ask (keep paused)`): settled every open contract—dedicated `ask-decision-question` action + HTTP route, client-generated `request_id` namespaced as `"ask:" + reqID`, nullable `decision_card_appends.user_question` column (next free revision after M3), `Source: "decision-question"` so `IsDecisionResponse()` and reviewer seeding stay clean, daemon admission label `"decision card question"`, complete file list across `daemon`/`server`/`client`/`cli`/`tui`/`web`, fixed TUI flight-completion handling so Ask does not mark the open card done, fixed all nonexistent test filter names, and added `-count=1`, `sumcheck`, `golangci-lint`, `l10ncheck`, and deterministic Playwright commands.
