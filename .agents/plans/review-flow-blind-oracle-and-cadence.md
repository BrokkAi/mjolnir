# Before-Push Code Review Slice 1: Blind-First Oracle, Subtractive Prompts, and 3-5-7 Check-In Cadence

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is checked into `.agents/plans/review-flow-blind-oracle-and-cadence.md` and must be maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

A five-day audit of Mjolnir development sessions from December 10 through December 15, 2026 (following the December 10 review-flow quick wins in `.agents/plans/review-flow-quick-wins.md`) observed that dropping `[P3]` eliminated `[P3]` tags completely (79 occurrences down to 0 across 2,267 reviewer rows) and coincided with the two-reviewer both-clean rate rising from 12.6% (89/708) to 16.5% (186/1,127), yet long review chains remain common. In December 14–15 daemon logs covering 53 completed trajectories started from Round 1, 28 of 53 (52.8%) ended by Round 2, whereas 22 of the 25 chains that reached Round 3 findings ran for 4 to 33 rounds (18 of 25 ran for 7 to 33 rounds); across the same logged trajectories, observed clean endpoints had a median cumulative diff of 7 files / 142 lines versus 56 files / 2,984 lines for non-clean or overridden endpoints. Across 271 Mjolnir review check-in cards in the five-day window (265 answered, 6 withdrawn), the user deviated from the agent's recommendation (picking another option or writing a note) on 77 of 265 answered cards (29.1%) — predominantly pushing for deletion, simplification, single ownership, or stopping an overbuilt loop. Inspecting 19 matched primary-to-oracle prompts showed all 19 pre-anchored the oracle with a preferred fix and asked for `agree | conditional | flip`, and `Oracle: conditional` was the single most common author-reported oracle prefix (97 of 234 labeled cards).

After this change lands, Mjolnir's before-push review loop changes in five coordinated ways with zero SQLite schema migrations, zero worker wire-protocol changes, and zero localization catalog updates:

1. **Upgrade-safe 3-5-7 check-in cadence:** Fresh review chains pause first after 3 consecutive complete findings rounds and then every 2 consecutive complete findings rounds after each check-in (rounds 3, 5, 7, 9, … on fresh chains; existing chains checked in at round 6 continue at 8, 10, …). Existing persisted stores upgrading to the new daemon never suffer a retroactive targetless pause on an already-delivered Round 5 verdict (`Round: 5, CheckedInRound: 3, LastCountedArmed: false`) and never drop an already-armed pause.
2. **Non-blocking Round 2 step-back nudge:** A complete non-clean Round 2 verdict appends a short non-blocking nudge telling the primary agent to check whether Rounds 1 and 2 hit the same mechanism, unswept sibling sites, or a fix-induced regression, and if so—and if `ask_oracle` is available—to consult `ask_oracle` blind before making further changes.
3. **Blind-first oracle consultation (scoped to open choices and review loops):** On open design choices, repeated review rounds, and check-in pauses, the primary consults `ask_oracle` blind first—sending only the user's literal goal, explicit constraints, repo/base/HEAD and diff size when relevant, exact `file:line` pointers, and factual findings or attempts without pitching a preferred fix or candidate menu—while still allowing explicit plan or diff audits when an artifact itself is the subject. The Round-3+ check-in footer drops Turn-1 `agree | conditional | flip` anchoring and requires reporting each distinct oracle position and dissent separately when a pool splits.
4. **Subtractive-first, override-falsifying `oracleInstructions`:** The oracle first separates explicit user requirements from agent- or reviewer-inferred requirements, tests at least one grounded subtractive or reuse path, checks the base branch and sibling features to separate newly introduced defects from pre-existing shared limitations, and traces a concrete before/after failure timeline before endorsing an override or deferral that touches state transitions, persistence, or invariants.
5. **Anti-stacking policy, Round 5+ non-patch default, and targeted rubric/PLANS refinements:** `reviewServerInstructions` prohibits stacking new feature commits onto the same unresolved review chain (while preserving published stacked branches and parallel worktrees); armed check-ins at Round 5 or later state that proposing "fix these findings and run another round" is no longer the default unless the remaining diff is small and bounded; `review_rubric.md` gains one comment-writing clarification (noting when sibling features on the base branch share the same limitation on an otherwise qualifying finding); and `.agents/PLANS.md` clarifies that ticking a final review/push Progress step ahead of the final push is expected rather than a defect.

Note on rollout timing: cadence changes take effect as soon as the upgraded daemon restarts; updated mailbox wording and MCP tool descriptions reach each session once its worker is replaced (during ordinary idle worker upgrade).

This slice lands before `.agents/plans/review-flow-pipeline-mechanics.md` (Slice 2), which later updates `review_rubric.md` and the reviewer instruction goldens on top of this commit.

## Progress

- [x] (2026-12-15 23:05Z) Fast-forwarded clone to `origin/master` (`d6eb2877f8`) and mapped all Slice 1 seams across `core`, `store`, `reviewhost`, `workermcp`, `worker`, `workerstaging`, `review`, `AGENTS.md`, and `docs/`.
- [x] (2026-12-15 23:12Z) Authored initial ExecPlan `.agents/plans/review-flow-blind-oracle-and-cadence.md`.
- [x] (2026-12-15 23:32Z) Completed two-oracle review (`gpt-6.3-astra` and `fable`), verified every finding against HEAD `d6eb2877f8`, and revised this ExecPlan to fix the Round-5/CheckedInRound-3 upgrade bug, settle every final prompt string, fix test/golden names, and move the ExecPlan-checkbox rule to `.agents/PLANS.md`.
- [x] Milestone 1: Implement upgrade-safe 3-5-7 cadence in `go/internal/core/storage.go` and update cadence tests and goldens.
- [x] Milestone 2: Update `go/internal/core/mailbox.go` for R2 non-blocking oracle nudge, blind-first check-in footer, R5+ non-patch default, and split-panel disclosure, plus mailbox tests and goldens.
- [x] Milestone 3: Update `oracleInstructions`, `reviewServerInstructions`, `OrchestratorInstructions`, `askOracleTool`, `proposeDecisionTool`, `review_rubric.md`, `go/internal/core/assets/skills/mj/SKILL.md`, `.agents/PLANS.md`, `.agents/docs/review-calibration-evaluation.md`, `AGENTS.md`, `docs/src/content/docs/{,es/,fr/,pt-br/}turn-review.md`, and all affected instruction goldens.
- [x] Milestone 4: Run full validation suite (`gofmt -l`, `go/scripts/build.sh`, `go/scripts/go-dev vet ./...`, `golangci-lint`, and package tests with `-count=1`), commit directly to `master`, pass `request_review`, and push to `origin/master`.

## Surprises & Discoveries

- Observation: Simply changing `ReviewChainState.IsArmed()` to `SaturatingSubUint32(c.Round, c.CheckedInRound) >= c.checkinInterval()` causes a **retroactive targetless pause on upgrade** for any persisted pre-upgrade chain at `{Round: 5, CheckedInRound: 3, LastCountedArmed: false}` (or `{8, 6}`, `{11, 9}`).
  Evidence: `go/internal/store/database_turn_reviews.go:211-226` deserializes `ReviewChainState` directly, and `go/internal/reviewhost/review_host_state.go:370-411` treats an armed chain with `CheckinTarget == nil` as a legacy chat/handback pause even on a card-capable primary, while `go/internal/store/database_review_delivery.go:111-175` preserves already-queued verdict mail as immutable. Computing `LastCountedArmed` inside `RecordFindingsRound` from `SaturatingSubUint32(chain.Round, chain.CheckedInRound) >= chain.checkinInterval()` and having `IsArmed()` check `elapsed >= ReviewCheckinInterval || (elapsed > 0 && c.LastCountedArmed)` eliminates the retroactive pause completely while keeping legacy armed states (including older rows without `LastCountedArmed`) armed and preserving zero schema/JSON changes.
- Observation: `ReviewPassEvidence` (`go/internal/core/review_verdict.go:114-125`) carries `ChainRound *uint32`, `Checkin *ReviewCheckinTarget`, and `CheckinDecisionIDs`, not `CheckedInRound`. Because an already-in-flight review can settle at Round 4 before a Round 3 check-in clears (`go/internal/core/storage.go:681-683`), `n >= 5` is not strictly synonymous with "second pause".
  Evidence: Direct inspection of `go/internal/core/storage.go:674-689` and `go/internal/core/review_verdict.go:114-125`. Phrasing the R5+ prompt as `"At round 5 or later on this review chain:"` is accurate in every case without adding a wire field to `ReviewPassEvidence`.
- Observation: `oracleInstructions` (`go/internal/core/session_instructions.go:257`) contradicts blind-first questions in two places (*"Each question includes the decision, the options and the evidence."* and *"whether each option meets them"*), and `:153-157` uses exact `strings.ReplaceAll` on `"Send each answer with the handback tool; Mjolnir delivers it to the primary."` for non-child oracles.
  Evidence: Direct inspection of `go/internal/core/session_instructions.go:151-160,254-257`. Additionally, `go/internal/core/assets/skills/mj/SKILL.md:151-156` instructs callers to send options, and `go/internal/workermcp/subagent_mcp_test.go:979-989` asserts exact prefix, suffix, length `<= 1800`, and exact `message` description on `ask_oracle`.
- Observation: Reviewer findings about ticking an ExecPlan Progress checkbox ahead of final push are actually rule-supported by `.agents/PLANS.md:91` (*"This section must always reflect the actual current state of the work."*), and `review_rubric.md:45` gives project rules precedence over generic rubric guidelines.
  Evidence: Direct inspection of `.agents/PLANS.md:91` and `go/internal/core/assets/instructions/review_rubric.md:45`. Putting the checkbox-sequencing rule in `.agents/PLANS.md` fixes the root cause at the right layer instead of adding a Mjolnir-specific rule to the product-wide review rubric.
- Observation: `go/internal/workerstaging/testdata/tests/golden/staged-session-instructions-opencode.txt` embeds `OrchestratorInstructions`, and the asynchronous review-chain golden is generated by `TestParallelFindingsKeepLaunchOrderWhenChildrenFinishOutOfOrder` (`go/internal/reviewhost/review_host_tests_group_a_test.go:1013,1082-1148`) via `reviewChainTranscript` (`:1088-1100`), not a `TestGoldenAsynchronousReviewResults` function.
  Evidence: Direct inspection of `go/internal/reviewhost/review_host_tests_group_a_test.go:1080-1148` and `go/internal/workerstaging/worker_binary_tests_part5_test.go:951-984,1036`.
- Observation: None of the agent instruction strings, MCP tool descriptions, or mailbox review verdict strings live in `go/internal/l10n` catalogs, so Slice 1 requires no `l10n` catalog updates. Do not modify recorded corpora in `tests/jev-scenarios/*.json`.
  Evidence: Read-only grep across `go/internal/l10n/catalogs/` at `d6eb2877f8`.

## Decision Log

- Decision: Keep `ReviewCheckinInterval uint32 = 3` (initial pause) and add `ReviewCheckinRepeatInterval uint32 = 2` (subsequent pauses after a check-in), applying the repeat interval only when `RecordFindingsRound` counts a distinct complete findings review (`chain.LastCountedArmed = SaturatingSubUint32(chain.Round, chain.CheckedInRound) >= chain.checkinInterval()`), and defining `IsArmed()` as `elapsed := SaturatingSubUint32(c.Round, c.CheckedInRound); return elapsed >= ReviewCheckinInterval || (elapsed > 0 && c.LastCountedArmed)`.
  Rationale: Fresh chains pause at Rounds 3, 5, 7, 9, …; existing upgraded chains at `{Round: 5, CheckedInRound: 3, LastCountedArmed: false}` stay unarmed (avoiding a retroactive targetless pause) and arm cleanly on their next distinct complete findings at Round 6 (then 8, 10, …); existing armed chains at `{Round: 6, CheckedInRound: 3}` stay armed; and `ResetReviewRounds` returns the chain to the 3-round initial threshold. Zero schema or wire changes.
  Date/Author: 2026-12-15 / coordinator + oracle panel (`gpt-6.3-astra`).
- Decision: Scope blind-first `ask_oracle` consultations to open design choices, repeated review rounds, and check-in pauses—explicitly allowing artifact audits ("review this specific plan or diff") and Turn-2 follow-ups—and keep the primary's own option-forming heuristics out of the Turn-1 oracle prompt. Always qualify `ask_oracle` mentions with *"if `ask_oracle` is available"* because the tool is gated on `[subagents.oracle]` and Mjolnir delegation.
  Rationale: Prevents anchoring the oracle on open/stuck decisions without breaking legitimate plan or diff review calls (such as reviewing an ExecPlan), and never instructs sessions without a configured oracle to call an unavailable tool.
  Date/Author: 2026-12-15 / user + coordinator + oracle panel.
- Decision: Gate the R5+ non-patch default wording in `go/internal/core/mailbox.go` on `evidence.Checkin != nil && n >= 5` and phrase it accurately as *"At round 5 or later on this review chain:"*, scoping override suggestions strictly to *"genuinely unrelated or shared limitations with a tracking issue"* (never *"non-critical items"*).
  Rationale: Avoids adding a wire field to `ReviewPassEvidence`, stays truthful even on jumped or legacy Round 6 chains, and preserves `AGENTS.md` and `reviewServerInstructions` policy requiring real introduced P2 bugs to be fixed.
  Date/Author: 2026-12-15 / coordinator + oracle panel.
- Decision: Put the sibling-limitation context note in the comment-writing list of `review_rubric.md` (`lines 23-30`, referencing "the base branch", not "master") and move the ExecPlan Progress-checkbox sequencing clarification into `.agents/PLANS.md` instead of `review_rubric.md`.
  Rationale: Keeping the sibling-limitation note in the comment-writing section ensures it only annotates already-qualifying introduced/exposed bugs; fixing the ExecPlan checkbox rule in `.agents/PLANS.md` removes the repo-rule conflict directly at its source rather than leaking Mjolnir repo conventions into a product-wide review rubric.
  Date/Author: 2026-12-15 / coordinator + oracle panel (`fable`).

## Outcomes & Retrospective

Implemented the new cadence and consultation guidance. The transcript covers pauses at rounds 3 and 5 across restart. Serialized upgrade fixtures cover both legacy outcomes. Integrated validation, review and push follow this commit.

## Context and Orientation

Mjolnir is a Go workspace rooted at `go/` (build runnable binaries with `go/scripts/build.sh`; run fast tests and `go vet` with `go/scripts/go-dev test -count=1 <pkg>` and `go/scripts/go-dev vet ./...`, where package paths are relative to `go/`). Running full tests that bind local sockets may require running outside the terminal sandbox; see `AGENTS.md`.

Key terms used in this plan:

- **Before-push review:** An asynchronous daemon-owned code review started by the `request_review` MCP tool. Its durable per-session state lives in `core.TurnReviewState` (`go/internal/core/storage.go:539-848`), keyed by repository worktree root path in `ReviewChains`.
- **Review chain and complete findings round:** Each `ReviewChainState` tracks `Round` (consecutive complete findings verdicts since the last clean review, `set_baseline`, or landing on the remote default branch—failed or incomplete reviews neither increment nor reset `Round`), `CheckedInRound` (the round at which the last user or parent check-in completed, starting at `0`), `LastCountedReviewID`, `LastCountedArmed` (whether the latest counted review armed a check-in), `CheckinDecisionID`, and `CheckinTarget`.
- **Armed check-in gate:** When `ReviewChainState.IsArmed()` returns `true`, the daemon refuses further `request_review` and `override_review` calls for that root until the user answers a `review_checkin` Decision Card (or replies on a legacy non-card gate) or an orchestrator's parent replies after `handback`.
- **Oracle (`ask_oracle`):** Mjolnir's optional read-only advisor (single model or concurrent pool across `[[subagents.oracle]]`), gated on Mjolnir delegation and a configured oracle. Its system instructions live in `oracleInstructions` (`go/internal/core/session_instructions.go:254-257`); its MCP schema lives in `go/internal/workermcp/subagent_mcp.go:1193-1204`.
- **Goldens:** Snapshot files verified by `core.AssertGolden` (`go/internal/core/golden.go:20-41`), updated by running the focused test with `TZ=UTC MJ_UPDATE_GOLDEN=1` and then rerunning without it. One exception: `go/internal/core/mailbox_test.go:174,307-312` reads `go/internal/core/testdata/mailbox/mailbox-events.txt` directly and prints the actual output on mismatch rather than using `MJ_UPDATE_GOLDEN=1`.

## Milestones

### Milestone 1: Upgrade-Safe 3-5-7 Check-In Cadence

Update `ReviewChainState` and `RecordFindingsRound` in `go/internal/core/storage.go` so fresh chains arm at Rounds 3, 5, 7, 9, …, upgraded unarmed `{Round: 5, CheckedInRound: 3, LastCountedArmed: false}` chains stay unarmed until their next distinct complete findings at Round 6 (then 8, 10, …), existing armed `{Round: 6, CheckedInRound: 3}` chains stay armed, and `ResetReviewRounds` restores the initial 3-round threshold. At the end of this milestone, `core`, `store`, and `reviewhost` cadence tests (including upgrade/restart regression tests and `reviewChainTranscript`) pass cleanly.

### Milestone 2: R2 Step-Back Nudge, Blind-First Check-In Footer, R5+ Non-Patch Default, and Split-Panel Disclosure

Update `go/internal/core/mailbox.go` (`DescribeMailboxEvent`, `case ReviewVerdictFindings:`) with exact finalized text for Round 2 non-clean verdicts, blind-first armed check-in footers, Round 5+ non-patch default wording, and split-panel oracle disclosure. At the end of this milestone, `go/internal/core/mailbox_test.go`, `go/internal/core/testdata/mailbox/mailbox-events.txt`, and `go/internal/reviewhost/testdata/tests/golden/asynchronous-review-results.txt` pass cleanly.

### Milestone 3: Subtractive Oracle Instructions, Anti-Stacking Policy, MCP Schemas, Rubric/PLANS Tweaks, and Docs

Apply exact finalized wording updates across `go/internal/core/session_instructions.go`, `go/internal/workermcp/subagent_mcp.go`, `go/internal/core/assets/instructions/review_rubric.md`, `go/internal/core/assets/skills/mj/SKILL.md`, `.agents/PLANS.md`, `.agents/docs/review-calibration-evaluation.md`, `AGENTS.md`, and `docs/src/content/docs/{,es/,fr/,pt-br/}turn-review.md`, and refresh all affected worker and workerstaging goldens (including `staged-session-instructions-opencode.txt`). At the end of this milestone, every test in `workermcp`, `worker`, `workerstaging`, and `review` passes cleanly.

### Milestone 4: Integrated Verification, Review, and Push

Run `gofmt -l`, `go/scripts/build.sh`, `go/scripts/go-dev vet ./...`, `(cd go && golangci-lint run ./...)`, and full tests (with `-count=1`) for all touched packages. Commit directly to `master`, call `request_review` in parallel with any slower suites, resolve any review findings, and push to `origin/master`. Do not run `scripts/install.sh`.

## Plan of Work

### Milestone 1 Edits

1. In `go/internal/core/storage.go` (lines 514–537 and 674–689):
   - Keep `const ReviewCheckinInterval uint32 = 3` (initial complete findings rounds before the first check-in) and add `const ReviewCheckinRepeatInterval uint32 = 2` (complete findings rounds between subsequent check-ins after the first).
   - Add `checkinInterval() uint32` on `*ReviewChainState`: returns `ReviewCheckinInterval` when `c.CheckedInRound == 0`, else `ReviewCheckinRepeatInterval`.
   - In `(*TurnReviewState).RecordFindingsRound` (line 685), compute the armed decision directly from the newly incremented round—NEVER by calling `chain.IsArmed()` (which would feed a previous affirmative `LastCountedArmed` back in):

         chain.Round = saturatingAddUint32(chain.Round, 1)
         chain.LastCountedReviewID = &reviewID
         chain.LastCountedArmed = SaturatingSubUint32(chain.Round, chain.CheckedInRound) >= chain.checkinInterval()

   - Update `(*ReviewChainState).IsArmed() bool` (lines 535–537):

         func (c *ReviewChainState) IsArmed() bool {
             elapsed := SaturatingSubUint32(c.Round, c.CheckedInRound)
             return elapsed >= ReviewCheckinInterval || (elapsed > 0 && c.LastCountedArmed)
         }

2. Update and add cadence and upgrade tests:
   - `go/internal/core/storage_test.go` (`TestReviewChainDeduplicatesRetriesAndRearmsAfterCheckin`, lines 17–52): verify fresh progression 1–2 unarmed → 3 armed → check-in at 3 → 4 unarmed → 5 armed → check-in at 5 → 6 unarmed → 7 armed → `ResetReviewRounds` restores 3-round initial threshold; ALSO add an explicit upgrade regression test verifying: (a) a serialized pre-upgrade `{Round: 5, CheckedInRound: 3, LastCountedReviewID: "r5", LastCountedArmed: false}` stays unarmed after deserialization, stays unarmed on retry of `"r5"`, and arms on a fresh `"r6"` (round 6), then after check-in at 6 stays unarmed at 7 and arms at 8; (b) a serialized pre-upgrade `{Round: 6, CheckedInRound: 3, LastCountedArmed: false}` (legacy row without affirmative snapshot) remains armed; (c) stale-card disarm (`RecordRootCheckinForDecision` with wrong round or mismatched card ID) does not clear the gate.
   - `go/internal/store/database_review_delivery_test.go` (`TestReviewVerdictArmsWithoutCreatingCardAtEveryCheckin`, lines 285–310): construct each review chain round via `RecordFindingsRound` (not by fabricating `{Round: 5, CheckedInRound: 3}` with `LastCountedArmed: false`), testing `{3, 5, 7, 9}` with check-in at each pause, and retain a compatibility check that a legacy `{Round: 6, CheckedInRound: 3}` still arms.
   - `go/internal/reviewhost/review_host_tests_group_c_test.go` (lines 867–948): keep retry deduplication assertions and extend coverage to verify Round 4 stays unarmed after a Round 3 check-in, Round 5 re-arms, and an upgraded persisted `{Round: 5, CheckedInRound: 3, LastCountedArmed: false}` is neither refused nor given a legacy target until a fresh Round 6 verdict arrives.
   - `go/internal/reviewhost/review_host_tests_group_a_test.go` (`reviewChainTranscript`, lines 1088–1148): update the comment (*"five reviews of one recurring finding, with the override and review refusals at the third and fifth round"*), loop limit from `round <= 6` to `round <= 5`, and refusal condition from `round == 3 || round == 6` to `round == 3 || round == 5`, keeping the restart and check-in card flow at Round 3 intact. Leave synthetic legacy Round 6 tests in `reviewhost/review_host_checkin_test.go:498-519`, `reviewhost/review_host_review_landing_test.go:435,479`, and `store/database_decisions_test.go:1007` untouched (they remain valid legacy compatibility tests).

### Milestone 2 Edits

In `go/internal/core/mailbox.go` (`DescribeMailboxEvent`, `case ReviewVerdictFindings:`, lines 1002–1039):

1. When `evidence.Checkin == nil`: keep the existing line 1009 (`footer = "For each finding you will not fix, call override_review now, before committing any change, with the finding and your reason. Fix the rest, commit, and call request_review again."`). When `evidence.ChainRound != nil && *evidence.ChainRound == 2`, append:

       footer += "\nRound 2 non-clean: before making further changes, check whether rounds 1 and 2 hit the same mechanism, unswept sibling sites, or a fix-induced regression. If so and `ask_oracle` is available, consult it blind (neutral facts, user goal, diff size, file:line pointers, and R1–R2 findings—without pitching a preferred fix) before coding the round 3 fix."

2. When `evidence.Checkin != nil`:
   - Keep `prefix` (line 1015) and the first option-forming sentence of `options` (line 1016: *"When you form options, look for: a structural change that removes the whole category of recurring findings by design, not one more patch per case; a simpler design that accepts a stated limitation in rare corner cases; paths that are almost the same and could become one shared path; and a clean subset that could be pushed first while the tricky pieces keep iterating."*).
   - Replace the remainder of `options` (the old `Say why your recommendation beats...` and `Oracle: agree | conditional | flip` sentences) with:

         " If `ask_oracle` is available, consult it blind first—before proposing options or naming your preferred fix—giving only the user's literal goal and explicit constraints, repo/base/HEAD and diff size, exact file:line pointers, and factual findings and attempts across rounds, and ask for its independent recommendation. Include the oracle's independent position in the check-in (when multiple oracles answer and split, report each distinct position and reason separately, including dissents, rather than collapsing them into one label). After checking the code, explain why your recommendation beats the strongest feasible alternative and name what it gives up."

   - When `n >= 5`, append to `options`:

         " At round 5 or later on this review chain: do not recommend \"fix these findings and run another round\" as the default unless the remaining diff is small and bounded—lead with splitting a clean subset, deleting or simplifying the recurring mechanism, or (for genuinely unrelated or shared limitations) overriding with a tracking issue."

   - Keep all three `*evidence.Checkin` branches (`ReviewCheckinTargetUser` with/without existing cards, `ReviewCheckinTargetCard`, `ReviewCheckinTargetParent`) intact so non-card and orchestrator paths stay preserved.

3. Update `go/internal/core/mailbox_test.go` (lines 174–220): add a Round 5 armed check-in event alongside the existing Round 2 and Round 3 events, run the test to inspect the rendered output, update `go/internal/core/testdata/mailbox/mailbox-events.txt` with the inspected output, and regenerate `go/internal/reviewhost/testdata/tests/golden/asynchronous-review-results.txt` using `TZ=UTC MJ_UPDATE_GOLDEN=1`.

### Milestone 3 Edits

1. `go/internal/core/session_instructions.go`:
   - Replace `oracleInstructions` (line 257) with the exact string below (note: preserves `"Send each answer with the handback tool; Mjolnir delivers it to the primary."` byte-identically for the non-child `strings.ReplaceAll` at lines 154–156):

         const oracleInstructions = "You are the oracle: a read-only advisor to another coding agent, the primary, which works in this workspace. The primary consults you before decisions it is unsure about, on stuck review loops, or to audit a specific plan or diff. First-turn questions may arrive blind (facts and constraints only, without pre-selected options) or may supply candidate options or an artifact to review.\n\nDo not change anything. Do not edit, create or delete files in the workspace, do not change git state, and do not run builds, tests, installs or other commands that write files. Read files, search, and run read-only commands such as git log, git show, git diff and grep. You may write notes only in your report directory.\n\nCheck the primary's claims against the code. Before evaluating any supplied options—or when consulted blind—first separate what the user explicitly asked for from requirements inferred by the primary or reviewers, and independently test at least one subtractive or reuse path (deleting the mechanism or duplicate mode, collapsing into an existing owner or platform abstraction, narrowing scope, or accepting a pre-existing shared limitation with a tracking issue), stating explicitly when none is viable. When reviewing code changes, check the base branch and sibling features to tell newly introduced defects from pre-existing shared limitations. Before endorsing an override or deferral that touches state transitions, persistence, or invariants, trace a concrete before/after failure timeline to verify it cannot silently lose user data or break an explicit invariant. Answer with: your recommendation; the requirements the choice must satisfy and how your recommendation (and any supplied options) compares against the strongest feasible alternative and its cost; the evidence, with file:line references; what would fail if your recommendation were wrong; the cheapest check that would falsify any critical unverified assumption; and what you could not verify. Say \"confirmed\", \"likely\" or \"unknown\" according to the evidence. Disagree with the primary when the evidence points the other way. If the question lacks what you need, say what is missing.\n\nSend each answer with the handback tool; Mjolnir delivers it to the primary. Later questions arrive as messages in this conversation, so you keep your earlier context. If later messages bring new evidence that undercuts an earlier answer of yours, revise your position explicitly."

   - Update `reviewServerInstructions` (line 203):
     - Immediately after the opening sentence (`"Commit review-ready code (formatted, building, with relevant checks updated) and call `request_review` before `git push` or opening a pull or merge request."`), insert: `" Commit and review in small, independently pushable slices rather than accumulating multi-thousand-line branches, and do not stack new feature commits onto the same unresolved review chain—finish, split a clean subset via worktree, or land the current slice first."`
     - Immediately after `"When a newly added mechanism keeps drawing edge-case findings across rounds, reconsider its shape by narrowing it, reusing an existing owner, or removing it."`, insert: `" When a second complete findings round hits the same mechanism or sibling sites—and at every check-in pause—consult `ask_oracle` blind first if it is available (neutral facts, user goal, diff size, file:line pointers, and prior findings without pitching a preferred fix) before designing the next change."`
     - Replace `"Three consecutive non-clean rounds pause `request_review` and `override_review` for a design-fragility check-in, even if you think a redesign is needed."` with: `"Three consecutive complete findings rounds pause `request_review` and `override_review` for a design-fragility check-in, and every two complete findings rounds after a check-in (rounds 3, 5, 7, … on a fresh chain), even if you think a redesign is needed."`

   - Update `OrchestratorInstructions` (line 219): replace `"After three consecutive non-clean review rounds, `request_review` and `override_review` pause; summarize recurring findings, evidence, and your recommendation and call `handback` for your parent's approval even if you believe a redesign is needed."` with:

         After three consecutive complete findings review rounds—and every two complete findings rounds after a check-in—`request_review` and `override_review` pause; if `ask_oracle` is available, consult it blind first (neutral facts, user goal, diff size, file:line pointers, and prior findings without pitching a preferred fix), then summarize recurring findings, evidence, the oracle's independent position, and your recommendation and call `handback` for your parent's approval even if you believe a redesign is needed.

2. `go/internal/workermcp/subagent_mcp.go` and `go/internal/workermcp/subagent_mcp_test.go`:
   - In `askOracleTool()` (lines 1193–1204), set the exact description (1,073 chars, well under the 1,800-char test limit, preserving the required prefix and suffix):

         "Consult a strong read-only advisor about a decision before you commit to it. Consult when a choice is hard to reverse or affects more than your change, and you cannot state what it must satisfy, why your choice satisfies each requirement (beyond \"tests pass\"), and what would fail if you were wrong. Also consult before giving up, escalating to a human, after two complete findings review rounds hitting the same mechanism or finding class, or before a third attempt at something that failed twice. Check facts yourself first; never use it for routine work. For open design choices, repeated review findings, and check-in pauses, consult blind first—send only the user's literal goal and hard constraints, repo/base/HEAD and diff size when relevant, exact file:line pointers, and factual findings or attempts without pitching a preferred fix or candidate menu (when auditing a specific plan or diff, state that explicitly). If you still favor a different path after reading the answer, follow up with your proposal and evidence. The oracle remembers your earlier questions and its answers, so a follow-up can build on them."

   - Set the `message` property description (line 1199) to:

         "Neutral problem statement and factual evidence (user goal, explicit constraints, exact file:symbol:line pointers, and what was tried or found). For open design choices and review check-ins, omit preferred fixes and candidate menus on the first turn; include a specific plan or options only when asking the oracle to review that artifact or on a follow-up. The oracle reads the shared workspace but not your conversation."

   - Update `TestOracleToolIsGatedAndNotReadOnlyHinted` (`go/internal/workermcp/subagent_mcp_test.go:984`) to expect that exact new `message` description while preserving all other assertions (`len <= 1800`, prefix, suffix, required fields, no annotations, child exclusion).
   - In `proposeDecisionTool()` (`go/internal/workermcp/subagent_mcp.go:1531`), replace `"Round-3/6/9"` with `"Round-3/5/7"`.

3. `go/internal/core/assets/instructions/review_rubric.md` (lines 23–30, comment-writing guidelines):
   - Append to item 5 (line 27: *"The comment should clearly and explicitly communicate the scenarios, environments, or inputs that are necessary for the bug to arise. The comment should immediately indicate that the issue's severity depends on these factors."*): `" If sibling features on the base branch already share the same limitation, note that as context in the finding so the author can decide whether to fix it structurally or track it."`
   - Do NOT add an ExecPlan-checkbox rule to `review_rubric.md`. Instead, update `.agents/PLANS.md` (line 91, inside `## Progress`) by adding one sentence: `"On the commit submitted for before-push review, you may mark a final validation/commit step complete once its checks pass even while review and push remain pending; reviewers should not flag that review-push sequencing."`
   - Update `.agents/docs/review-calibration-evaluation.md` (lines 16–22) to note that when a qualifying finding touches a limitation shared by sibling features on the base branch, noting that context helps the author weigh a structural fix against tracking.

4. `go/internal/core/assets/skills/mj/SKILL.md` (lines 151–156):
   - Update `"send the decision, options and evidence"` to `"send the decision, facts, explicit constraints, and file:line evidence (for open design choices and review check-ins, consult blind first without pitching a preferred fix or candidate menu)"`.

5. Refresh all four worker/workerstaging golden sets with `TZ=UTC MJ_UPDATE_GOLDEN=1` on the focused tests, then inspect `git diff` and rerun without the env var:
   - `go/internal/worker/testdata/tests/golden/session-instructions-{parent,reviewer,oracle}.txt` (`TestGoldenSessionInstructionsByDurableRole` in `go/internal/worker/acp_instructions_test.go`)
   - `go/internal/workerstaging/testdata/tests/golden/staged-session-instructions-{kimi,muse-native,grok,opencode}.txt` (`TestGoldenSessionInstructionsAreAppendedOnceToEachFreshNativeStage` in `go/internal/workerstaging/worker_binary_tests_part5_test.go`)

6. Policy and user documentation:
   - `AGENTS.md` (line 33): update *"Three consecutive non-clean review rounds trigger a design-fragility check-in"* to *"Three consecutive complete findings review rounds trigger a design-fragility check-in, and every two complete findings rounds after a check-in (rounds 3, 5, 7, … on a fresh chain)"*.
   - `docs/src/content/docs/turn-review.md` (lines 42–64, including the `## Round 3 check-in` heading -> `## Design check-in pauses`) and its three translations (`docs/src/content/docs/{es,fr,pt-br}/turn-review.md`): update check-in cadence wording to first pause after 3 complete findings rounds and subsequent pauses every 2 complete findings rounds after a check-in (rounds 3, 5, 7, … on fresh chains), and keep the baseline vs. declined-findings distinction accurate.

## Concrete Steps

All commands run from the repository root:

1. After Milestone 1 edits:

       go/scripts/go-dev test -count=1 ./internal/core/... -run 'TestReviewChain'
       go/scripts/go-dev test -count=1 ./internal/store/... -run 'TestReviewVerdictArmsWithoutCreatingCardAtEveryCheckin'
       go/scripts/go-dev test -count=1 ./internal/reviewhost/... -run 'Test.*Checkin|TestParallelFindingsKeepLaunchOrderWhenChildrenFinishOutOfOrder'

2. After Milestone 2 edits, update `go/internal/core/testdata/mailbox/mailbox-events.txt` from the inspected test output and regenerate the reviewhost golden:

       go/scripts/go-dev test -count=1 ./internal/core/... -run 'TestGoldenMailbox|TestMailbox'
       TZ=UTC MJ_UPDATE_GOLDEN=1 go/scripts/go-dev test -count=1 ./internal/reviewhost/... -run 'TestParallelFindingsKeepLaunchOrderWhenChildrenFinishOutOfOrder'
       go/scripts/go-dev test -count=1 ./internal/reviewhost/... -run 'TestParallelFindingsKeepLaunchOrderWhenChildrenFinishOutOfOrder'

3. After Milestone 3 edits, regenerate instruction goldens and rerun cleanly without `MJ_UPDATE_GOLDEN`:

       go/scripts/go-dev test -count=1 ./internal/workermcp/... -run 'TestOracleToolIsGatedAndNotReadOnlyHinted|TestOracleIsListedForEachPrimaryRoleOnlyWhenEnabled|TestReviewCheckinDecisionToolSchema'
       TZ=UTC MJ_UPDATE_GOLDEN=1 go/scripts/go-dev test -count=1 ./internal/worker/... -run 'TestGoldenSessionInstructionsByDurableRole'
       go/scripts/go-dev test -count=1 ./internal/worker/... -run 'TestGoldenSessionInstructionsByDurableRole'
       TZ=UTC MJ_UPDATE_GOLDEN=1 go/scripts/go-dev test -count=1 ./internal/workerstaging/... -run 'TestGoldenSessionInstructionsAreAppendedOnceToEachFreshNativeStage'
       go/scripts/go-dev test -count=1 ./internal/workerstaging/... -run 'TestGoldenSessionInstructionsAreAppendedOnceToEachFreshNativeStage'

4. Milestone 4 integrated verification (launch `request_review` once compilation and focused checks pass and are committed, in parallel with any slow full suites):

       gofmt -l go/internal/core go/internal/store go/internal/reviewhost go/internal/workermcp
       go/scripts/build.sh
       go/scripts/go-dev vet ./...
       (cd go && golangci-lint run ./...)
       go/scripts/go-dev test -count=1 ./internal/core/... ./internal/review/... ./internal/reviewhost/... ./internal/workermcp/... ./internal/worker/... ./internal/workerstaging/... ./internal/store/...
       git diff --check

Expected output: `gofmt -l` prints nothing, `go/scripts/build.sh` builds `go/bin/mj` and `go/bin/mj-worker` with exit `0`, `go-dev vet ./...` and `golangci-lint run ./...` exit `0` with no findings, every listed Go test package prints `ok`, and `git diff --check` prints nothing. (If any pre-existing unrelated failure appears in `store`, confirm against `origin/master` before deciding.)

## Validation and Acceptance

Acceptance is verified by concrete tests proving every contract:

1. **Fresh cadence & upgrade safety (`go/internal/core/storage_test.go`, `go/internal/store/database_review_delivery_test.go`, `go/internal/reviewhost/review_host_tests_group_c_test.go`):**
   - Fresh chain: R1–R2 unarmed, R3 armed, check-in at R3, R4 unarmed, R5 armed, check-in at R5, R6 unarmed, R7 armed, `ResetReviewRounds` restores initial 3-round threshold.
   - Pre-upgrade `{Round: 5, CheckedInRound: 3, LastCountedReviewID: "r5", LastCountedArmed: false}` stays unarmed on load and on retry of `"r5"`, arms on fresh `"r6"` with a card target, and after check-in at 6 stays unarmed at 7 and arms at 8.
   - Pre-upgrade `{Round: 6, CheckedInRound: 3, LastCountedArmed: false}` remains armed.
   - Stale-card disarm fails closed.
2. **Mailbox rendering (`go/internal/core/mailbox_test.go`, `go/internal/reviewhost/review_host_tests_group_a_test.go`):**
   - R2 non-clean includes the non-blocking `"if ask_oracle is available"` blind nudge without pausing.
   - R3 armed requires blind-first consultation without `agree | conditional | flip` anchoring and requires per-member split-panel disclosure.
   - R5 armed includes `"At round 5 or later on this review chain:"` non-patch default wording without suggesting overriding introduced P2 bugs.
3. **Tool schemas, instructions, and goldens (`workermcp`, `worker`, `workerstaging`):**
   - `TestOracleToolIsGatedAndNotReadOnlyHinted` passes (`len <= 1800`, prefix/suffix intact, new `message` description asserted, non-child exclusion intact).
   - Non-child `oracleInstructions` replacement (`session_instructions.go:154-156`) still matches and swaps `"handback tool"` to `"last message"`.
   - All seven instruction goldens (`session-instructions-{parent,reviewer,oracle}.txt` and `staged-session-instructions-{kimi,muse-native,grok,opencode}.txt`) match the new prompts cleanly.

## Idempotence and Recovery

All edits in Slice 1 are pure Go source, embedded Markdown prompt, golden fixture, and documentation changes with zero SQLite migrations or relay wire-format changes. Rerunning tests or golden updates is idempotent. Because `IsArmed()` preserves compatibility with pre-upgrade `{5, 3}` and `{6, 3}` rows, rolling back Slice 1 via `git revert` is safe with no persistent store repair (note that any chain checked in at Round 5 under the new build will simply wait 3 rounds to Round 8 under an older build).

## Artifacts and Notes

Audit evidence motivating this plan (all read-only from live Mjolnir SQLite, Dec 14–15 daemon logs, and indexed transcripts, excluding Bifrost and benchmark arms; observational telemetry, not controlled causal proof):

    Dec 5-10 vs Dec 10-15 (Mjolnir equal-duration windows):
      [P3] tag occurrences: 79 -> 0 (across 2,267 reviewer rows)
      Both-clean rate (2-reviewer runs): 12.6% (89/708) -> 16.5% (186/1,127)

    Dec 14-15 daemon logs (53 completed R1-start Mjolnir trajectories):
      Exit R1:    21 (39.6%) — 20 clean, 1 override
      Exit R2:     7 (13.2%) —  7 clean, 0 override  (52.8% done by R2)
      Exit R3:     3 ( 5.7%) —  1 clean, 2 override
      Exit R4-R6:  4 ( 7.5%) —  3 clean, 1 override
      Exit R7-R33: 18 (34.0%) — 6 clean, 12 override
      Observed cumulative diff medians: clean endpoints 7 files / 142 lines vs non-clean/other endpoints 56 files / 2,984 lines

    Dec 10-15 Mjolnir check-in cards (271 total; 265 answered, 6 withdrawn):
      By round: R3=97, R6=63, R9=37, R12+=74 (up to R45)
      User deviated (non-recommended option or note): 77/265 (29.1%)
      Matched primary->oracle prompts pre-anchored with recommendation: 19/19

## Interfaces and Dependencies

In `go/internal/core/storage.go`:

    // ReviewCheckinInterval is the completed findings rounds before the first
    // supervisor check-in on a chain.
    const ReviewCheckinInterval uint32 = 3

    // ReviewCheckinRepeatInterval is the completed findings rounds between
    // subsequent supervisor check-ins after the first check-in on a chain.
    const ReviewCheckinRepeatInterval uint32 = 2

    func (c *ReviewChainState) checkinInterval() uint32 {
        if c.CheckedInRound == 0 {
            return ReviewCheckinInterval
        }
        return ReviewCheckinRepeatInterval
    }

    func (c *ReviewChainState) IsArmed() bool {
        elapsed := SaturatingSubUint32(c.Round, c.CheckedInRound)
        return elapsed >= ReviewCheckinInterval || (elapsed > 0 && c.LastCountedArmed)
    }

No new packages, external dependencies, SQLite migrations, or worker relay protocol versions are introduced by Slice 1.

## Revision Note (2026-12-15, post two-oracle review)

Revised after independent code verification by two oracles (`gpt-6.3-astra` and `fable`) at HEAD `d6eb2877f8`:
- Fixed a confirmed upgrade bug in `ReviewChainState.IsArmed()` where persisted pre-upgrade `{Round: 5, CheckedInRound: 3, LastCountedArmed: false}` chains would have retroactively armed a targetless pause on daemon restart; `RecordFindingsRound` now computes `LastCountedArmed` directly against `checkinInterval()` and `IsArmed()` reads `elapsed >= ReviewCheckinInterval || (elapsed > 0 && c.LastCountedArmed)`.
- Settled every final prompt string (`oracleInstructions`, `reviewServerInstructions`, `OrchestratorInstructions`, `askOracleTool`, `mailbox.go`, `SKILL.md`), resolved contradictions in `oracleInstructions`, preserved the exact `strings.ReplaceAll` handback sentence and `ask_oracle` test bounds (`<= 1800` chars, prefix/suffix), scoped blind-first to open decisions/review loops (preserving explicit plan/diff audits), added `"if ask_oracle is available"` guards, and replaced repo-specific `"master"` wording with `"the base branch"`.
- Moved the sibling-limitation note to the comment-writing section of `review_rubric.md`, moved the ExecPlan Progress-checkbox sequencing clarification to `.agents/PLANS.md`, corrected the audit diff-median attribution, replaced nonexistent `TestGoldenAsynchronousReviewResults` with `TestParallelFindingsKeepLaunchOrderWhenChildrenFinishOutOfOrder` (`reviewChainTranscript`), added missed `staged-session-instructions-opencode.txt`, and standardized all test commands with `-count=1`, `gofmt`, and `golangci-lint`.
