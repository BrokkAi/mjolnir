# Before-Push Code Review Quick Wins (Rubric, Advisory Oracle, Context Fidelity, Baseline Declines, and Telemetry)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is checked into `.agents/plans/review-flow-quick-wins.md` and must be maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

Across a forensic audit of Mjolnir and Bifrost session transcripts (including the controlled 34-arm Dec 9 Mjolnir benchmark where 34 of 34 arms paused at round 3 and 82 of 91 raw open round-3 findings were real), most long review loops came from structural or fix-induced defects rather than hallucinated reviewer bugs, while roughly a quarter came from review-pipeline friction and roughly 13 percent of sampled direct user check-in pauses rejected the agent's recommended option (often collapsing after a single question about a runner-up or sunk cost).

After this change lands, users and agents get four low-risk improvements with zero SQLite schema migrations, zero worker wire-protocol changes, and zero fragile parsing of plain-text reviewer output:

1. Reviewers stop emitting low-severity nice-to-have items (dropping `[P3]` entirely from the rubric and its calibration doc, because `[P3]` previously blocked pushes and incremented the round-3 check-in counter under the binary `No findings.` contract), and judge only behavior introduced or newly exposed by the change (clarifying moved/reformatted code is not new behavior) and reachable under real caller and type contracts. Repository rule attribution stays unchanged so conventions such as `"Which tests to add"` remain enforceable. Authors receive concise high-level instructions to commit review-ready work, address underlying contracts instead of isolated sites, reconsider newly added mechanisms that repeatedly draw findings, and link or file a tracking issue (where the project tracks issues and filing is permitted) when overriding unrelated pre-existing defects instead of pulling them into the current review.
2. When a review chain pauses at a check-in (rounds 3, 6, 9, and so on), the armed verdict asks the agent to say why its recommendation beats the strongest alternative after checking it against the code, name what it gives up, and — whenever the existing `ask_oracle` tool is available — consult the oracle on the recommendation and strongest alternative and add its verdict to the check-in in one line (`Oracle: agree | conditional | flip — <reason>`). The standing `oracle` instructions gain two general sentences (applicable to every consultation, not only code review) encouraging fair code checks of rejected alternatives and explicit revision when later evidence undercuts an earlier answer. The Settings `oracle` help copy and embedded skill documentation explain this review role, and every successful Settings save emits a non-blocking localized warning while automatic before-push review is enabled by default without a configured `[[subagents.oracle]]` model (noting that individual sessions can override either setting). Running the oracle advisory-first improves pause cards immediately and produces paired records inside existing `decision_cards` storage to calibrate a future autonomous round-3 gate without prematurely wiring a daemon pause transition or hosted Jev classifier.
3. Reviewers gain two missing pieces of context without adding free-form primary-agent self-narration: the already-persisted commit hash from the previous counted findings round (hash only, no embedded patch, accurately describing the baseline-to-captured tree range as the full unreviewed range and reminding incremental reviews to consult `git log --oneline`), and delivered user Decision Card responses (`decision-response:<id>`), which `SeedFromSession` currently skips completely because they materialize as `core.TranscriptBodyMessage` instead of `core.TranscriptBodyUser`. Prompt and comment wording accurately disclose that a decision answer quotes the agent-written card and that only the selection and note are the user's.
4. Advancing a review base mid-branch with `set_baseline` resets the review round and check-in fields in place via `TurnReviewState.ResetReviewRounds(root)` without discarding `DeclinedFindings` or altering `LastHeadCommit`; retained declined findings continue clearing through the exact existing triggers (a clean review, or the head commit they were recorded against landing on the remote default branch). Finally, the daemon emits best-effort flat `log/slog` info events after durable push-review verdict delivery (one `push review completed` event per root with the pre-reset round ordinal, plus one `push review reviewer` event per reviewer with role, profile, model, effort, and outcome) and after durable `override_review` recording (`push review overridden`), giving direct parseable telemetry in Mjolnir's text daemon log.

Bespoke agent-authored `propose_decision` review check-in cards (replacing the immutable daemon-synthesized `Continue`, `Redesign`, and `Push a clean subset` buttons) are intentionally left out of this plan because the peer **Priority Dashboard** session already owns that queued slice directly behind its current Slice B push. That slice leaves `decision_cards` persisting `options_json` (including `recommended`) alongside the chosen option and note, and emits bespoke option labels and consequences through `FormatDecisionResponseMailboxText`, which our `SeedFromSession` change will immediately surface to reviewers.

## Progress

- [x] (2026-12-10 13:50Z) Completed multi-worker read-only audit of Mjolnir and Bifrost session logs and mapped Mjolnir's before-push review pipeline.
- [x] (2026-12-10 16:37Z) Confirmed QW4 alignment with peer session Priority Dashboard: it owns bespoke `propose_decision` review check-in cards; this plan owns prompts, oracle settings copy and save warning, reviewer context fidelity, `set_baseline` decline retention, and structured review daemon logs.
- [x] (2026-12-10 16:41Z) Mapped settings-save, transcript-projection, driver-snapshot, `AdvanceReviewBases`, and `reviewhost` logging seams via read-only workers and fast-forwarded `master` cleanly to `origin/master` at `391a1fbb2`.
- [x] (2026-12-10 16:45Z) Authored initial `.agents/plans/review-flow-quick-wins.md`.
- [x] (2026-12-10 17:06Z) Received conditional approval from peer session MJ Advisor (32 verified points against `391a1fbb2`) and folded every accepted revision into this ExecPlan.
- [x] (2026-12-10 17:09Z) Implemented Slice A via `qw1-prompts` (review rubric, calibration doc, standing instructions, branch-neutral armed check-in footer).
- [x] (2026-12-10 17:12Z) Implemented Slice B via `qw1-settings-oracle` (`Config.ReviewWithoutOracle`, localized `client.ReviewWithoutOracleWarning`, `oracle` schema help and embedded docs, TUI non-lagging save warning, server `settingsDocument.Warnings`, Web notice/toast, l10n catalog updates, and extended tests).
- [x] (2026-12-10 17:11Z) Implemented Slices C and D combined via `qw2-qw3-qw4-review` (`TurnReviewSeed.PreviousHeads`, `RepositoryCapture.PreviousHead`, `ReviewPrompt` wording, `SeedFromSession` inclusion of `IsDecisionResponse()`, `TurnReviewState.ResetReviewRounds`, updated `set_baseline` copy, flat best-effort `slog.Info` review/override events, and updated/extended tests).
- [x] (2026-12-10 17:34Z) Rebuilt `go/internal/server/data/web/dist`, refreshed expected goldens (scoped `viewer-settings-exchange.txt` strictly to the Oracle help string by moving the review-on save assertion after the recorded loop), replaced bare `"%s %s"` in `setup_results.go` with full-sentence localized strings across `es`, `fr`, and `pt-BR`, and passed `SettingsView.test.tsx`, `projects.unit.test.mjs`, `dist.unit.test.mjs`, `./internal/l10n`, `./internal/cli`, `./internal/workermcp`, and focused Go tests across all modified packages.
- [x] (2026-12-10 17:48Z) Filed GitHub issue `#1943` for `OperationRequestReserveBase` lacking `CheckinRefusal`, ran full validation across touched packages plus Playwright deterministic (32/32), merged `origin/master` (`3c3a4b031`) rebuilding `web/dist`, resolved review feedback by moving the TUI oracle warning ahead of save boilerplate (`Saved — %s`) with refreshed catalogs, and requested final review prior to push.

## Surprises & Discoveries

- Observation: Delivered Decision Card answers are currently completely invisible to before-push reviewers.
  Evidence: `core.DecisionResponseMailboxEvent` (`go/internal/core/decision.go:393-395`) writes a mailbox message with key `decision-response:<DecisionID>` and `SenderUser`. Transcript projection (`go/internal/transcript/projection_observation.go:1273-1297`) emits it with `StableID = core.MessageItemID(event.Key)` (`message:decision-response:<id>`) and body type `core.TranscriptBodyMessage`, not `core.TranscriptBodyUser`. `reviewhost.SeedFromSession` (`go/internal/reviewhost/review_host_reviewer.go:478-514`) only type-asserts `core.TranscriptBodyUser`, skipping every Decision Card receipt. `msg.Event.IsDecisionResponse()` (`core/decision.go:402-408`) already verifies source `decision` and `SenderUser`, and `msg.Event.MessageText()` (`core/mailbox.go:119`) returns `(string, bool)`.
- Observation: `FormatDecisionResponseMailboxText` (`core/decision.go:367-391`) quotes the agent-written card headline, selected option label, and consequence (labelled `"agent-authored, for reference only"`).
  Evidence: Direct check cited in MJ Advisor review item 15. Including receipts requires softening the doc comment at `review_host_reviewer.go:473-477` and prompt line at `go/internal/review/lanes.go:171` to note that decision answers quote the agent-written card and only the selection and note are the user's.
- Observation: Pinning `LastHeadCommit = base.Commit` on `set_baseline` clears retained declines too early and overloads `LastHeadCommit`.
  Evidence: `CommitLandedOnRemoteDefault` (`go/internal/workerreview/capture.go:588-611`) returns true when a commit is an ancestor of the locally fetched `refs/remotes/origin/HEAD` (no fetch) and excluded from the captured range. When `base = C`, `C` is always excluded; once prerequisite `C` lands on `origin/HEAD`, pinning `LastHeadCommit = C` would drop declines filed against unlanded commits after `C` and cause `PreviousHeads` / `previous_head` telemetry to report the pinned base instead of the last counted findings head. Zeroing only the round and check-in fields in place via `ResetReviewRounds(root)` avoids both bugs.
- Observation: `OperationRequestReserveBase` (`go/internal/reviewhost/review_host_operations.go:213-221`) does not call `CheckinRefusal`, unlike `OperationRequestReserveOverride` (`:204-206`), and `TestAnswerAfterBaselineClearsGate` (`go/internal/reviewhost/review_host_checkin_test.go:229-260`) locks in calling `set_baseline` on an armed round-3 gate.
  Evidence: Preserving `DeclinedFindings` across `set_baseline` lowers the friction of calling `set_baseline` to clear a pause on an earlier reviewed commit. Leave `ReserveBase` unchanged in this task and file a tracking GitHub issue so the owner can decide separately whether to enforce `CheckinRefusal` there.
- Observation: `core.SubagentConfig.OracleConfigured()` (`go/internal/core/config.go:960`) is already the single owner checking for a configured non-blank oracle model, and `dashboardIoUpdateSetupSaved` (`go/internal/cli/dashboard_io.go:489-494`, populated at `dashboard_io_spawn.go:947` from `daemon/daemon_terminal_setup.go:62-79`) already receives the freshly saved `update.config`, even though `dashboard_io.go:1703-1707` intentionally passes potentially lagging `c.controller.Config` to `SetupSaved`.
  Evidence: Direct reads at `391a1fbb2`. Computing `saved && update.config.ReviewWithoutOracle()` in `dashboard_io.go` avoids stale-config false alarms or missed warnings while keeping `c.controller.Config` assignment intact.
- Observation: The daemon logger prints text output in display form (`client/logging.go:281-289`, `logfmt/logging.go:388-400`), so slice-valued `slog` attributes are not cleanly parseable.
  Evidence: Cited by MJ Advisor item 9. Emitting flat events (`push review completed` per root, `push review reviewer` per reviewer, `push review overridden` per root) stays trivially parseable.
- Observation: `slot.Reviewers` aligns positionally with `driver.Snapshot().Roles`.
  Evidence: `review_host_persist.go:130,138-146,164,257`, `review_host_recovery.go:24,86`, and `review_host_reviewer_child.go:202,226-232`. When `len(prepared.Reviewers) == 0`, the driver still starts one placeholder role via `max(len(prepared.Reviewers), 1)`, so lookups guard `index < len(slot.Reviewers)`.
- Observation: Four additional golden files beyond `session-instructions-{parent,oracle}.txt` embed `review_rubric.md`.
  Evidence: `go/internal/worker/testdata/tests/golden/session-instructions-reviewer.txt` and `go/internal/workerstaging/testdata/tests/golden/staged-session-instructions-{grok,kimi,muse-native}.txt`.
- Observation: A `diff_since_prev_nonprod_only` telemetry field cannot be computed honestly from daemon memory today because `core.RepoDelta.Files` lists baseline-to-head paths rather than previous-round-to-head paths.
  Evidence: `go/internal/core/relay_protocol.go:914-946`. Logging `changed_files`, `changed_lines`, `previous_head`, `head_commit`, and `base_commit` avoids adding a blocking worker Git RPC.
- Observation: New Go user-facing interface text must go through `go/internal/l10n` (`l10n.T` / `l10n.F` or per-client `l10n.Localizer`) with all language catalogs updated and translated in the same commit via `go -C go/scripts/l10ncheck run . -update ../..`.
  Evidence: `AGENTS.md:474-497`.

## Decision Log

- Decision: Remove `[P3]` entirely from `go/internal/core/assets/instructions/review_rubric.md` (and `.agents/docs/review-calibration-evaluation.md:9-15`) rather than suppressing it only on rounds 2 and later, without naming `"(P3)"` after removing the level, and keep `review.ReviewOutputVerdict`'s exact `No findings.` sentinel without adding a severity parser.
  Rationale: Under the binary blocking contract, `[P3] – Low. Nice to have.` contradicted the rubric's own non-blocking filter and could bounce an otherwise clean first review into an override or extra round.
  Date/Author: 2026-12-10 / user + coordinator (doc sync and wording refined per MJ Advisor item 26).
- Decision: Keep `Repository Rule Attribution` (`go/internal/core/assets/instructions/review_rubric.md:46-52`) unchanged instead of removing `"convention"`.
  Rationale: Narrowing that paragraph to hard correctness, security, and architectural invariants was not explicitly requested by the user and would prevent reviewers from enforcing repository rules phrased as conventions (such as `AGENTS.md`'s `"Which tests to add"`). Call this choice out explicitly in the handback so the user can opt in later if desired.
  Date/Author: 2026-12-10 / coordinator (per MJ Advisor item 27).
- Decision: Keep rubric and standing-instruction edits at the level of observable criteria and principles instead of step-by-step tactical checklists, and make the pre-existing issue-filing clause safe for sessions without GitHub credentials (`core/state.go:2817-2818`) and forks of third-party repositories.
  Rationale: Guidelines 4 and 7 already forbid pre-existing and speculative findings; tightening them to distinguish moved/reformatted code from new behavior and require reachability under real caller and type contracts scales better with stronger models. Qualifying issue filing to projects that track issues where the agent may file avoids steering unauthenticated sessions into dead ends.
  Date/Author: 2026-12-10 / user + coordinator (refined per MJ Advisor item 28).
- Decision: Keep `oracleInstructions` (`go/internal/core/session_instructions.go:242`) completely general across all `ask_oracle` call sites, and add concise branch-neutral review-pause guidance solely inside the shared `options` string of `go/internal/core/mailbox.go:999`.
  Rationale: `ask_oracle` is called outside code review too. Avoiding `"before presenting the check-in"` stays accurate on the current pre-created card branch (where the card already exists when the verdict arrives and the user may answer mid-consult) as well as Priority Dashboard's upcoming bespoke `propose_decision` card branch, and avoids duplicating the existing `options` prompt hints (`simpler design`, `shared path`, `clean subset`).
  Date/Author: 2026-12-10 / user + coordinator (refined per MJ Advisor item 25).
- Decision: Run `ask_oracle` in advisory-first mode at armed check-ins rather than letting it auto-unlock the pause gate now, and defer hosted Jev classifier work.
  Rationale: Advisory consultation needs no pause state-machine mutation and gathers paired `(options, oracle verdict, user choice)` data inside `decision_cards` so any future single-use autonomous round-3 gate or hosted classifier can be backtested against real user choices.
  Date/Author: 2026-12-10 / user + coordinator.
- Decision: Expose `func (c *Config) ReviewWithoutOracle() bool` using `c != nil && c.Review.IsPush() && !c.Subagents.OracleConfigured()`, emit localized warning text via `client.ReviewWithoutOracleWarning(loc l10n.Localizer) string`, and warn on **every** successful Settings save while the condition holds (dropping prior `previous`/`page` diff gating).
  Rationale: Reuses the two existing single-owner predicates (`IsPush()` and `OracleConfigured()`), matches the user's literal wording ("warn on save if autoreview is enabled w/o oracle"), avoids `reflect.DeepEqual` hazards on nil-vs-empty slices, legacy normalization, and merged concurrent HTTP drafts (`server_settings.go:813-860`), and satisfies `AGENTS.md`'s localization policy. The wording clarifies this describes the Settings default because individual sessions can override either setting.
  Date/Author: 2026-12-10 / coordinator (per MJ Advisor items 17–21).
- Decision: Carry `PreviousHeads map[string]string` (`json:"previous_heads,omitempty"`) on daemon-only `core.TurnReviewSeed` instead of adding a field to `core.RepoDelta`, decide eligibility once in `HostState.openReview` (`chain.Round > 0`, `!slices.Contains(landed, root)`, non-empty `LastHeadCommit` differing from both `BaseCommit` and `HeadCommit`), and treat the map as immutable thereafter.
  Rationale: `RepoDelta` is a strict daemon-worker wire struct. Deciding once in `openReview` and copying verbatim inside `review/driver.go`'s `job()` maintains a single decision point; immutability is required because `driver.go:54-56,67-82` shallow-copies `Seed`. Only the commit hash string is passed into the prompt — never a patch body or extra diffstat — and wording explicitly warns that `git -C <root> diff <hash> <captured-tree>` may include history merged in since because the baseline is a synthesized tree.
  Date/Author: 2026-12-10 / user + coordinator (refined per MJ Advisor items 11–12).
- Decision: Include delivered `IsDecisionResponse()` messages chronologically inside `SeedFromSession`'s `userMessages` list (unpacking `text, ok := msg.Event.MessageText()`), keeping `task` on the latest real `TranscriptBodyUser` prompt and falling back after the loop to the **latest** decision response text only when `task == ""`.
  Rationale: Reuses `core.MailboxEvent.IsDecisionResponse()`, prevents an empty `<user_message>` tag in `UserMessagesPacket` when only decision receipts appear after a context boundary, and marks the latest (not oldest) decision as `current_outer_turn` in that fallback case. Bounded by `BoundReviewSection`'s 128 KiB window (only roughly the final 32 KiB tail survives truncation, so a long or older receipt can still be cut).
  Date/Author: 2026-12-10 / coordinator (refined per MJ Advisor items 13–16).
- Decision: Keep declined findings across manual `set_baseline` via an in-place `TurnReviewState.ResetReviewRounds(root string)` helper that zeroes `Round`, `CheckedInRound`, `CheckinDecisionID`, `CheckinTarget`, and `LastCountedArmed` while preserving `LastHeadCommit` and `LastCountedReviewID` — abandoning the earlier draft's `LastHeadCommit = base.Commit` pin. Leave `AdvanceReviewBases` untouched and leave `OperationRequestReserveBase` unchanged while filing a GitHub issue noting it lacks `CheckinRefusal`.
  Rationale: Preserving `LastHeadCommit` eliminates early drop of declines on unlanded commits after a prerequisite `C` merges and keeps `LastHeadCommit`'s documented single meaning ("the commit the latest counted findings review captured"). Declines with no chain row or no head wait for a clean review, matching existing behavior without `set_baseline`. Note this mechanism swap from the draft pin to the user in the final report.
  Date/Author: 2026-12-10 / coordinator (per MJ Advisor items 1–6).
- Decision: Emit best-effort flat `log/slog` info events after durable commit (`push review completed` per root carrying the review's pre-reset round ordinal, `push review reviewer` per reviewer joined positionally with `slot.Reviewers`, and `push review overridden` per repository root). Drop the process-global `slog.SetDefault` unit test.
  Rationale: A daemon crash between `CommitDelivery` and handling `ReviewStepPushDelivered` can drop the log line, so delivery logging is best-effort rather than strictly guaranteed. Capturing the round ordinal before `AdvanceReviewBases` runs on a clean verdict prevents clean reviews from logging `chain_round=0`. Flat lines stay parseable in Mjolnir's text daemon log format.
  Date/Author: 2026-12-10 / coordinator (per MJ Advisor items 7–10).
- Decision: Expose Web save warnings via `Warnings []string` tagged `json:"warnings,omitempty"` on `settingsDocument` and display them in `SettingsView.tsx` notice text plus a `'info'` toast (matching the existing `'info' | 'success' | 'error'` toast union).
  Rationale: `omitempty` preserves byte-identical JSON when no warning fires and surfaces transient save feedback regardless of active page. Because this changes a shared wire type, validation includes `tests/e2e/web` unit and deterministic Playwright checks.
  Date/Author: 2026-12-10 / coordinator (validation extended per MJ Advisor items 22–23).
- Decision: Split implementation across three parallel `subtle` workers — Slice A (`qw1-prompts`), Slice B (`qw1-settings-oracle`), and Slices C+D combined (`qw2-qw3-qw4-review`) — with strictly disjoint file ownership, followed by serialized build, web bundle rebuild, golden refresh, and test execution.
  Rationale: Combining C and D avoids overlapping edits in `go/internal/reviewhost` (where D reads C's `Seed.PreviousHeads`). Avoiding concurrent Go builds prevents cache contention and mixed intermediate errors across package `core`.
  Date/Author: 2026-12-10 / coordinator (per MJ Advisor item 31).

## Outcomes & Retrospective

Implemented all four quick wins with zero SQLite schema migrations, zero worker wire-protocol changes, and zero output-parser changes (initial commit `ffc8d60aa`, upstream merge `cfa4876c5`, plus TUI footer warning-order follow-up). Filed `BrokkAi/mjolnir#1943` for deciding whether `OperationRequestReserveBase` should enforce `CheckinRefusal` now that manual `set_baseline` preserves `DeclinedFindings`. Round 1 and round 2 review overrides recorded the intentional existing per-root `LastHeadCommit` lifecycle for `DeclinedFindings`, empty `l10n.detected` handling under `auto` (matching upstream `33dec0440`), uniform `BoundReviewSection` truncation of decision receipts, and preserving `Seed.Task` as the latest typed outer user prompt for `BriefWriterPrompt`. Note: `golangci-lint` is not installed locally in this environment (CI runs the pinned version from `mise.toml`), and the full `./internal/worker` package hit Go's 10-minute timeout under host contention while running unrelated move-receipt tests (only `TestGoldenSessionInstructionsByDurableRole` failed and was refreshed and verified green; no Go code under `go/internal/worker/` was edited). `scripts/install.sh` was not run.

## Context and Orientation

Mjolnir is the Go module rooted at `go/` (run unit tests with `go/scripts/go-dev test <pkg>` from the repository root, where package paths are relative to `go/`, using elevated permissions per `AGENTS.md` because tests bind local sockets; build runnable binaries with `go/scripts/build.sh`; build the embedded Web viewer bundle from `web/` into `go/internal/server/data/web/dist`).

A **before-push review** is an asynchronous daemon-owned check started by the `request_review` MCP tool. `go/internal/reviewhost/` runs a serialized event loop owning per-session `core.TurnReviewState` (`go/internal/core/storage.go:495-820`), which stores `ReviewChains` (keyed by repository worktree root path, tracking `Round`, `CheckedInRound`, `CheckinDecisionID`, `CheckinTarget`, `LastCountedReviewID`, `LastCountedArmed`, and `LastHeadCommit`), `PushFindings`, and `DeclinedFindings`.

When a review opens in `HostState.openReview` (`go/internal/reviewhost/review_host_persist.go:102-160`), the daemon captures each repository's synthesized `baseline` tree (which already includes merged-in history) and `captured` HEAD tree through `mj-worker`, builds a `core.TurnReviewSeed` via `SeedFromSession` (`go/internal/reviewhost/review_host_reviewer.go:473-514`), clears roots listed in `landed`, and runs hidden read-only reviewer child sessions through `go/internal/review/driver.go`. Reviewers receive `go/internal/core/assets/instructions/review_rubric.md` (embedded in `core.CodexReviewRubric`) and a prompt from `review.ReviewPrompt` (`go/internal/review/lanes.go:154-181`), which calls `repositoriesSection` (`lanes.go:121-150`) and `UserMessagesPacket` (`lanes.go:95-117`, capped to 128 KiB by `BoundReviewSection` in `go/internal/review/review.go:33-61`, where only roughly the first three quarters and final 32 KiB survive truncation). `review.ReviewOutputVerdict` (`go/internal/review/verdict.go:20-32`) treats only exact trimmed `No findings.` (ASCII case-insensitive) as clean.

When all reviewers finish, `go/internal/reviewhost/review_host_resolve.go:213-250` updates `state.ReviewChains` (incrementing via `RecordFindingsRound` for complete findings verdicts, recording heads via `RecordChainHeads`, or calling `AdvanceReviewBases(roots)` at `:245` when `recorded` is true for a clean verdict) and persists via `CommitDelivery` (`:443-455`). Durable outcomes return on the serialized loop at `case ReviewStepPushDelivered:` (`go/internal/reviewhost/review_host_dispatch.go:676-702`). Every third consecutive complete findings round (`ReviewCheckinInterval = 3`) arms `chain.IsArmed()` and appends the armed check-in footer from `go/internal/core/mailbox.go:990-1021`.

The **oracle** is Mjolnir's read-only frontier advisor (`[[subagents.oracle]]`, `core.SubagentConfig.OracleConfigured()` at `go/internal/core/config.go:960`), exposed as `ask_oracle` and guided by `oracleInstructions` (`go/internal/core/session_instructions.go:242`). Global Settings share `go/internal/client/settings_schema.go` across the terminal UI (`go/internal/tui/`) and HTTP/Web viewer (`go/internal/server/server_settings.go`, `web/src/features/settings/SettingsView.tsx`). Automatic before-push review enablement has one predicate: `ReviewConfig.IsPush()` (`go/internal/core/config.go:570-577`). Terminal saves return the freshly saved `core.Config` inside `dashboardIoUpdateSetupSaved.config` (`go/internal/cli/dashboard_io.go:489-494`, `dashboard_io_spawn.go:947`, `daemon/daemon_terminal_setup.go:62-79`) before invoking `DashboardState.SetupSaved` (`go/internal/tui/setup_results.go:275-307`).

## Milestones

Milestone 1 (Slice A) sharpens `review_rubric.md` (dropping `[P3]`, tightening guidelines 4 and 7, deleting conflicting `suggestion`-block bullets, keeping `Repository Rule Attribution` untouched), syncs `.agents/docs/review-calibration-evaluation.md`, adds high-level principles and safe pre-existing issue-filing guidance to `reviewServerInstructions`, adds two context-general fairness/revision sentences to `oracleInstructions`, adds the concise branch-neutral alternative-comparison and advisory `ask_oracle` sentence to `go/internal/core/mailbox.go:999`, and updates all instruction/mailbox golden fixtures outside `go/internal/review/testdata/`.

Milestone 2 (Slice B) adds `Config.ReviewWithoutOracle() bool`, localized `client.ReviewWithoutOracleWarning(loc l10n.Localizer) string`, updates the localized `oracle` help copy at `go/internal/client/settings_schema.go:1292` and embedded docs, wires the non-blocking save warning into TUI (using `update.config.ReviewWithoutOracle()` from `go/internal/cli/dashboard_io.go` so it cannot lag behind the saved config), HTTP `settingsDocument.Warnings`, and `web/src/features/settings/SettingsView.tsx` (notice plus `'info'` toast), translates new entries across all `go/internal/l10n/catalogs/` files, and extends the existing TUI and server settings tests.

Milestone 3 (Slices C + D combined) adds immutable daemon-only `TurnReviewSeed.PreviousHeads` (decided once in `openReview` when `chain.Round > 0`, not landed, and distinct from base and head), forwards `RepositoryCapture.PreviousHead` verbatim in `driver.go`, renders the orientation-only hash line (with `shellQuote(root)`) and truthful `ReviewPrompt` range/log/decision-quote wording in `review/lanes.go`, surfaces chronological `IsDecisionResponse()` receipts in `SeedFromSession` (setting `task` to the latest decision only when `task == ""`), adds `TurnReviewState.ResetReviewRounds(root)` for `OperationRequestFinishBase` with updated `set_baseline` wording, emits best-effort flat `slog.Info` lines for `push review completed` (with pre-reset round ordinal), `push review reviewer` (joined positionally with `slot.Reviewers`), and `push review overridden`, and updates/extends the existing repository tests (plus one `SeedFromSession` ordering test).

Milestone 4 integrates the three slices: rebuilds `go/internal/server/data/web/dist` once, verifies `l10ncheck`, refreshes shared `go/internal/review/testdata/review-prompt*.txt` goldens and any remaining exact golden diffs, checks `gofmt`, runs focused Go tests, `web` tests, and `tests/e2e/web` unit + deterministic Playwright suites, updates this ExecPlan, commits staged changes directly on `master`, requests review in parallel with `go/scripts/build.sh`, `go/scripts/sumcheck`, `golangci-lint run ./...`, and full touched-package tests, pushes once clean, and files the GitHub issue for `OperationRequestReserveBase`.

## Plan of Work

Run Milestones 1, 2, and 3 concurrently using three `subtle` workers with strictly disjoint file ownership. Workers perform file edits only (plus Slice B updating/verifying `go/internal/l10n/catalogs/` without racing Go builds in other workers; to keep the shared checkout contention-free, run Go builds/tests and the `web/dist` build sequentially during Milestone 4, with Slice B running only `go -C go/scripts/l10ncheck run . -update ../..` if needed or letting the integration step run `l10ncheck`—actually, give Slice B sole ownership of `go/internal/l10n/catalogs/` and let Slice B skip Go tests until Milestone 4, or serialize `l10ncheck` cleanly right after edits; `l10ncheck` runs its own tool module `go/scripts/l10ncheck` reading Go ASTs without mutating repo builds, so Slice B may run `go -C go/scripts/l10ncheck run . -update ../..` after editing `config.go`, `settings_schema.go`, `setup_results.go`, and `server_settings.go`, since none of those files are touched by Slices A or C+D).

### Slice A (`qw1-prompts`)
Owned files:
- `go/internal/core/assets/instructions/review_rubric.md`
- `.agents/docs/review-calibration-evaluation.md`
- `go/internal/core/session_instructions.go`
- `go/internal/core/mailbox.go`
- Non-shared goldens (if updated cleanly; Milestone 4 verifies all goldens via tests): `go/internal/worker/testdata/tests/golden/session-instructions-{parent,oracle,reviewer}.txt`, `go/internal/workerstaging/testdata/tests/golden/staged-session-instructions-{grok,kimi,muse-native}.txt`, `go/internal/core/testdata/mailbox/mailbox-events.txt`, `go/internal/reviewhost/testdata/tests/golden/asynchronous-review-results.txt` (do **not** touch `go/internal/review/testdata/review-prompt*.txt`).

Edits:
1. `go/internal/core/assets/instructions/review_rubric.md`:
   - Guideline 4 (`line 15`): require the change itself to introduce or newly expose the defect, clarifying that moved or reformatted code is not new behavior.
   - Guideline 7 (`line 18`): require flagged failure states to be reachable under real caller and type contracts rather than speculated.
   - Delete the three `suggestion`-block bullets (`lines 42-44`) that conflict with `"Do not generate a fix."` (`line 65`).
   - Leave `Repository Rule Attribution` (`lines 46-52`) untouched.
   - Priority scale (`line 56`): delete `[P3] – Low. Nice to have.`, keeping `[P0]`, `[P1]`, and `[P2]`, and add `"Do not report nice-to-have improvements."` (without naming `P3`).
2. `.agents/docs/review-calibration-evaluation.md:9-15`: remove the `P3` definition so it matches `review_rubric.md` (`P0`–`P2` only).
3. `go/internal/core/session_instructions.go`:
   - `reviewServerInstructions` (`line 188`): change the opening clause to ``Commit review-ready code (formatted, building, with relevant checks updated) and call `request_review`...``. Right after the sentence telling authors to fix the rest, commit, and request review again, add concise principle guidance: address the underlying contract across its instances rather than patching only the cited site; when a newly added mechanism keeps drawing edge-case findings across rounds, reconsider its shape by narrowing it, reusing an existing owner, or removing it. Replace `"Fix real P2 bugs when the design is sound; never override real bugs to save a round."` with `"Fix real P2 bugs introduced or newly exposed by your change when the design is sound; never override them to save a round. For unrelated pre-existing defects, link a tracking issue, or file one if this project tracks issues and you may file there, and override with that reference (otherwise give the reason) instead of expanding the review."` Update the closing `set_baseline` clause to state that `set_baseline` marks commits through `commit` as reviewed to advance the review base and reset the round counter earlier on an unmerged branch, while previously declined findings stay active until a clean review or until the reviewed commits land on the remote default branch.
   - `oracleInstructions` (`line 242`): insert two context-general sentences containing zero review-specific wording:
     - Right after `"Disagree with the primary when the evidence points the other way."`, insert: `"Give rejected alternatives and simpler shapes—including reusing an existing mechanism or dropping unnecessary scope—a fair check against the code, and name the cheapest check that would falsify any critical unverified assumption."`
     - At the end of the final paragraph (`"...so you keep your earlier context."`), append: `"If later messages bring new evidence that undercuts an earlier answer of yours, revise your position explicitly."`
4. `go/internal/core/mailbox.go:999`: append strictly to the shared `options` string literal (leaving the three surrounding target branches at lines 1001–1018 structurally untouched for clean merge with Priority Dashboard):
   `"Say why your recommendation beats the strongest alternative after checking it against the code, and name what it gives up. If `ask_oracle` is available, consult it on your recommendation and the strongest alternative, and add its verdict to the check-in in one line (`Oracle: agree | conditional | flip — <reason>`)."`

### Slice B (`qw1-settings-oracle`)
Owned files:
- `go/internal/core/config.go`
- `go/internal/client/settings_schema.go`
- `go/internal/core/assets/skills/mj/references/configuration.md`
- `go/internal/core/assets/skills/mj/SKILL.md`
- `go/internal/cli/dashboard_io.go`
- `go/internal/tui/setup_results.go` (and any other direct callers of `SetupSaved` in `go/internal/tui/` or `go/internal/cli/`)
- `go/internal/server/server_settings.go`
- `go/internal/l10n/catalogs/*.json`
- `go/internal/tui/setup_tests_goldens_test.go` (and `go/internal/tui/testdata/tests/golden/global-subagents.txt` if affected)
- `go/internal/server/server_settings_test.go`
- `web/src/api/types.ts`
- `web/src/features/settings/SettingsView.tsx` (and `web/src/features/settings/SettingsView.test.tsx` only to assert the warning path if minimal and consistent with existing file)
(Do **not** run `npm run build` into `go/internal/server/data/web/dist` until Milestone 4 integration.)

Edits:
1. `go/internal/core/config.go` (beside `ReviewConfig.IsPush()` at lines 570–577):
   Add `func (c *Config) ReviewWithoutOracle() bool { return c != nil && c.Review.IsPush() && !c.Subagents.OracleConfigured() }`.
2. `go/internal/client/settings_schema.go`:
   - At `case last == "oracle":` (line 1292), return `l10n.T("Optional. Read-only advisor for hard questions, and consulted for a second opinion when before-push review pauses at a check-in.")`.
   - Export `func ReviewWithoutOracleWarning(loc l10n.Localizer) string` returning `loc.T("Before-push review is enabled by default without a [[subagents.oracle]] model, so review check-in pauses will skip the oracle second opinion (individual sessions can override either setting).")`. (Verify `l10n.Localizer.T` on zero `Localizer{}` returns English text verbatim.)
3. `go/internal/core/assets/skills/mj/references/configuration.md` (lines 557–569, 618–619) and `go/internal/core/assets/skills/mj/SKILL.md` (lines 148–151): briefly note that `oracle` / `ask_oracle` is also consulted for a second opinion when before-push review pauses at a check-in.
4. Terminal UI (`go/internal/cli/dashboard_io.go:1696-1707`, `go/internal/tui/setup_results.go:275-307`, plus all `SetupSaved` call sites in tests/production):
   - Extend `SetupSaved(generation uint64, config core.Config, reviewWithoutOracle bool, err error)`.
   - In `go/internal/cli/dashboard_io.go:1707`, pass `saved && update.config.ReviewWithoutOracle()` (leaving `c.controller.Config` as the `config` argument so its existing contract stays unchanged).
   - In `DashboardState.SetupSaved`, when `err == nil && reviewWithoutOracle`, include `client.ReviewWithoutOracleWarning(l10n.Current())` in the notice via complete localized sentence format strings (both in the active-dialog branches and in the dismissed-modal early return at lines 278–280).
5. HTTP server (`go/internal/server/server_settings.go:47-51`, `759-860`):
   - Add `Warnings []string` tagged ``json:"warnings,omitempty"`` to `settingsDocument`.
   - Inside `saveDraftSettings` / `saveSettings`, reuse the already-decoded saved `core.Config` (`savedCfg`); whenever `savedCfg.ReviewWithoutOracle()` is true (unconditionally on every successful save while the condition holds), set `rendered.Warnings = []string{client.ReviewWithoutOracleWarning(loc)}` using the saved/client `l10n.Localizer` (check `savedCfg` for the language setting via `l10n.For(...)`, matching `go/internal/daemon/daemon_process_run.go:165`).
6. Web viewer (`web/src/api/types.ts`, `web/src/features/settings/SettingsView.tsx:710-711`):
   - Add `warnings?: string[];` to `SettingsDocument`.
   - On successful save in `SettingsView.tsx`, when `saved.warnings?.length` is non-zero, combine `'Settings saved.'` with `saved.warnings.join(' ')` for `setNotice` and call `pushToast('info', savedMessage)`; otherwise keep `'Settings saved.'` and `'success'`.
7. Localization catalogs: after checking `.agents/docs/translation-glossary.md`, run `go -C go/scripts/l10ncheck run . -update ../..` and translate every newly added empty entry in `go/internal/l10n/catalogs/*.json` accurately.
8. Tests (extending existing coverage per `AGENTS.md` `"Which tests to add"`):
   - Extend `TestGoldenGlobalSubagentDiscoveryAndSave` (`go/internal/tui/setup_tests_goldens_test.go:604`) (and `global-subagents.txt` golden if the oracle help text appears there) to exercise the updated `SetupSaved` signature and verify the warning text appears when push review is enabled without oracle.
   - Extend `TestSettingsRoutesHideLiteralSecretsAndSaveThroughTheSharedModel` (`go/internal/server/server_settings_test.go:87`) to cover `warnings` populated when `Review.IsPush() && !Subagents.OracleConfigured()` and omitted otherwise.
   - Update any existing callers of `SetupSaved` to pass `false` (or the appropriate `cfg.ReviewWithoutOracle()` bool).

### Slices C + D (`qw2-qw3-qw4-review`)
Owned files:
- `go/internal/core/review_driver.go`
- `go/internal/core/review_driver_test.go`
- `go/internal/core/storage.go`
- `go/internal/review/lanes.go`
- `go/internal/review/driver.go`
- `go/internal/review/lanes_test.go`
- `go/internal/reviewhost/review_host_persist.go`
- `go/internal/reviewhost/review_host_reviewer.go`
- `go/internal/reviewhost/review_host_events.go`
- `go/internal/reviewhost/review_host_operations.go`
- `go/internal/reviewhost/review_host_set_base.go`
- `go/internal/reviewhost/review_host_resolve.go`
- `go/internal/reviewhost/review_host_dispatch.go`
- `go/internal/reviewhost/review_host_override_push.go`
- `go/internal/workermcp/subagent_mcp.go`
- `go/internal/reviewhost/review_host_tests_group_c_test.go`
- `go/internal/reviewhost/review_host_checkin_test.go`
- `go/internal/reviewhost/review_host_review_landing_test.go`
- Existing reviewer seed test file (add one `SeedFromSession` ordering test inside an existing `go/internal/reviewhost/*_test.go` rather than creating a project-named test file)
(Do **not** edit `go/internal/core/mailbox.go`, `go/internal/core/session_instructions.go`, `go/internal/core/config.go`, or `go/internal/review/testdata/review-prompt*.txt` — Milestone 4 regenerates/updates `review-prompt*.txt` with both A and C present.)

Edits:
1. `go/internal/core/review_driver.go:335-369`: add `PreviousHeads map[string]string` tagged ``json:"previous_heads,omitempty"`` to `TurnReviewSeed` and its `MarshalJSON` anonymous output struct. Treat the map as immutable once assigned (since `review/driver.go:54-56,67-82` shallow-copies `Seed`).
2. `go/internal/reviewhost/review_host_persist.go:118-137`: inside `openReview`, initialize `var previousHeads map[string]string`. When `owner, held := s.ReviewState[sessionID]; held`, for each `delta` in `prepared.Captured`, skip if `slices.Contains(landed, delta.Root)`. Look up `chain, ok := owner.Part.ReviewChains[delta.Root]`; only when `ok && chain.Round > 0 && chain.LastHeadCommit != nil && *chain.LastHeadCommit != ""` and `*chain.LastHeadCommit` differs from both non-nil `delta.BaseCommit` and non-nil `delta.HeadCommit`, store `previousHeads[delta.Root] = *chain.LastHeadCommit` (allocating the map lazily so it remains `nil` when empty). Assign `seed.PreviousHeads = previousHeads` without cloning `ReviewChains` and without ever mutating the map afterward.
3. `go/internal/review/lanes.go`:
   - Add `PreviousHead *string` to `RepositoryCapture` (lines 22–32).
   - In `repositoriesSection` (lines 121–150), when `repository.PreviousHead != nil && *repository.PreviousHead != ""`, emit one line using the existing `shellQuote(repository.Root)` helper:
     ``Previous round's head: <hash> (orientation only: `git -C <quoted-root> diff <hash> <captured-tree>` shows what changed since that round and may include history merged in since; the review scope is still baseline tree to captured tree)``
   - In `ReviewPrompt` (lines 164–171): replace `"Review the code changes made since the last review..."` with `"Review the full unreviewed changes between each repository's baseline tree and captured tree and provide prioritized findings."`, add one short sentence reminding reviewers that on an incremental multi-commit branch they should inspect `git log --oneline` before flagging something as missing in case an earlier unlanded commit already handled it (do **not** add any instruction to verify whether prior findings are fixed), and qualify line 171 (`"The primary agent's own account of its work is not provided."`) with `"When a decision response appears among user messages, it quotes the agent-written card for reference; only the user's selection and note are theirs."`
4. `go/internal/review/driver.go`: in `job()`, read `if prev, ok := d.seed.PreviousHeads[delta.Root]; ok && prev != ""` and set `capture.PreviousHead = &prev` (fresh per-iteration copy; no re-check of base/head because `openReview` is the single decision point).
5. `go/internal/reviewhost/review_host_reviewer.go:473-514`:
   - Update the `SeedFromSession` doc comment to note that delivered user Decision Card responses quote agent-written card text (labelled for reference) and only the selection and note are user-authored.
   - Alongside `core.TranscriptBodyUser`, handle `core.TranscriptBodyMessage` when `msg.Event != nil && msg.Event.IsDecisionResponse()`. Unpack `raw, ok := msg.Event.MessageText()`, continue if `!ok`, `text := strings.TrimSpace(raw)`, continue if `text == ""`. Append `core.UserMessagePrompt(text)` chronologically to `userMessages`, and record `latestDecision = text`. After the loop finishes, if `task == ""`, set `task = latestDecision`.
6. `go/internal/core/storage.go` (near `AdvanceReviewBases`, lines 792–812):
   - Leave `AdvanceReviewBases` untouched.
   - Add `func (s *TurnReviewState) ResetReviewRounds(root string)`: if `chain, ok := s.ReviewChains[root]; ok`, set `chain.Round = 0`, `chain.CheckedInRound = 0`, `chain.CheckinDecisionID = nil`, `chain.CheckinTarget = nil`, `chain.LastCountedArmed = false`, assign `s.ReviewChains[root] = chain`, and leave `LastHeadCommit`, `LastCountedReviewID`, and `DeclinedFindings` untouched. (If absent, return without creating an entry.)
7. `go/internal/reviewhost/review_host_operations.go:274-283`: inside `case OperationRequestFinishBase:`, when `request.Changed` is true, call `owner.Part.ResetReviewRounds(request.Root)` instead of `AdvanceReviewBases`. Leave `OperationRequestReserveBase` (lines 213–221) untouched. Do **not** add a `Commit` field to `OperationRequestFinishBase`.
8. `go/internal/reviewhost/review_host_set_base.go:87` and `go/internal/workermcp/subagent_mcp.go:1265`:
   - Line 87: `"Later reviews of %s start from commit %s. The review round counter is reset; previously declined findings stay active until a clean review or until the reviewed commits land on the remote default branch."`
   - Line 1265: `"Mark commits through `commit` as reviewed to advance the review base and reset the round counter earlier on an unmerged branch; previously declined findings stay active until a clean review or until the reviewed commits land on the remote default branch."`
9. Best-effort flat `log/slog` telemetry:
   - In `go/internal/reviewhost/review_host_resolve.go` (right around lines 213–246, **before** `if recorded { state.AdvanceReviewBases(roots) }`), compute `loggedRounds := make(map[string]int, len(roots))`: for a clean verdict (`recorded`), record `state.ReviewChains[root].Round + 1` (the ordinal of this clean review round); for all other verdicts (where complete findings already ran `RecordFindingsRound`), record `state.ReviewChains[root].Round`. Carry `LoggedRounds map[string]int` on `ReviewStepPushDelivered` (inspect `review_host_events.go` and `review_host_resolve.go` return struct and populate it alongside `step.Chains`).
   - In `go/internal/reviewhost/review_host_dispatch.go`, inside `case ReviewStepPushDelivered:` after the `if step.Result.Err != nil` early return (`line 694`) and inside `if slot, held := s.Reviews[key]; held` (`line 695`), right before `slot.Driver.Complete()`, call `logPushReviewCompleted(sessionID, key.ReviewID, slot, step.Result.Value, step.State.ReviewChains, step.Chains, step.LoggedRounds)`. That helper reads `snap := slot.Driver.Snapshot()`, computes `stacked := stackedByRoot(snap.Deltas)` once, and emits flat events (no slice attributes):
     - One `slog.Info("push review completed", ...)` per `delta` in `snap.Deltas` with `session_id`, `review_id`, `root`, `chain_round` (`loggedRounds[delta.Root]`), `checkin_armed` (`chains[delta.Root].IsArmed() || deliveredChains[delta.Root].CheckinTarget != nil`), `base_commit`, `previous_head` (`snap.Seed.PreviousHeads[delta.Root]`), `head_commit`, `stacked` (`stacked[delta.Root]`), `changed_files` (`len(delta.Files)`), `changed_lines` (`delta.ChangedLines`), `verdict` (`"clean"`, `"findings"`, or `"failed"`), and `complete` (`verdict.IsComplete()`).
     - One `slog.Info("push review reviewer", ...)` per index `i, role := range snap.Roles` with `session_id`, `review_id`, `role` (`string(role.Role)`), `profile`, `model`, `effort` (populated from `slot.Reviewers[i]` when `i < len(slot.Reviewers)`, reading `Profile`, `Main.Model`, and `Main.Effort` as `""` when nil), and `outcome` (`"clean"`, `"findings"`, `"failed"`, or `"pending"`).
   - In `go/internal/reviewhost/review_host_override_push.go`, immediately after `link.AskSaved(ctx, OperationRequestFinishOverride{})` returns `nil` (`line 179`), iterate sorted roots of `findings.Trees` and emit one flat `slog.Info("push review overridden", "session_id", sessionID, "review_id", findings.ReviewID, "root", root, "override_count", len(overrides), "base_moved", baseMoved)` per root.
10. Tests (extending existing files per `AGENTS.md` `"Which tests to add"` — no `slog.SetDefault` unit test and no new `review_host_*_test.go` files):
    - `go/internal/core/review_driver_test.go:54-89`: cover `TurnReviewSeed` JSON round-trip with `previous_heads` populated and decoding when omitted.
    - `go/internal/review/lanes_test.go`: add a `PreviousHead` case if needed alongside the existing `review-prompt*.txt` goldens (`lines 144-147`).
    - `go/internal/reviewhost/review_host_tests_group_c_test.go:1390-1444` and `go/internal/reviewhost/review_host_checkin_test.go:229-258`: update assertions from cleared declines to retained declines with zeroed round/check-in state (and updated confirmation text).
    - `go/internal/reviewhost/review_host_review_landing_test.go`: extend to assert that declines survive manual `set_baseline` (preserving `LastHeadCommit` while resetting rounds to 0, without surfacing `PreviousHeads` when `Round == 0`) and clear once the previously reviewed head reports landed on remote default (and that a prerequisite `set_baseline` commit landing does not prematurely drop declines from a later reviewed head).
    - Add one `SeedFromSession` ordering test inside an existing `go/internal/reviewhost/` test file covering interleaved user prompts and `IsDecisionResponse()` messages, ignored non-decision mailbox messages, `task` staying on the latest user prompt, and `task` falling back to the **latest** (not oldest) decision response when no user prompt exists.

## Concrete Steps

All Go commands run from `/home/jonathan/Projects/mjolnir/.mj/clones/a070d017cc07e6c702b5f8e9c49b04ae` using `go/scripts/go-dev` (package paths relative to `go/`). Use elevated sandbox permissions for `go test` and Playwright as required by `AGENTS.md` (sockets/loopback). Web commands run in `web/`; end-to-end web checks run in `tests/e2e/web/`.

1. Spawn three `subtle` workers in parallel: `qw1-prompts` (Slice A), `qw1-settings-oracle` (Slice B), and `qw2-qw3-qw4-review` (Slices C + D).
2. Once all three finish, run serialized integration:
   - Refresh `go/internal/review/testdata/review-prompt*.txt` and any remaining golden fixtures matching the intentional copy edits.
   - Verify `go -C go/scripts/l10ncheck run . ../..` reports zero missing/empty entries.
   - Run `npm run build` in `web/` once to rebuild `go/internal/server/data/web/dist`.
   - Run `gofmt -l` on changed Go files.
   - Run focused `go/scripts/go-dev test` across `./internal/core ./internal/client ./internal/review ./internal/reviewhost ./internal/worker ./internal/workerstaging ./internal/tui ./internal/cli ./internal/server ./internal/workermcp`.
   - Run `web` `SettingsView` unit test plus, in `tests/e2e/web`, `node --test *.unit.test.mjs` and `npx playwright test --project deterministic`.
3. Update `Progress` and `Outcomes & Retrospective` in this ExecPlan, verify `git status`, stage only touched repository files (never `.mj/agents/`), commit directly on `master`, and call `request_review` in parallel with `go/scripts/build.sh`, `go/scripts/sumcheck`, `golangci-lint run ./...` (from `go/`), and any remaining full-package tests.
4. Resolve any valid review findings (recording declined findings via `override_review` before committing fixes) and re-review until clean. If `git push` is rejected due to upstream motion, configure `git config merge.l10n-catalog.driver "python3 go/scripts/l10ncheck/merge.py %O %A %B"`, fetch and merge `origin/master` (never rebase), rebuild/test overlapping files (including `web/dist` if `web/` diverged with Priority Dashboard), re-review only if conflict resolution or edits were made, and push `master` to `origin/master`. Do not run `scripts/install.sh`.
5. File a GitHub issue in `BrokkAi/mjolnir` noting that `OperationRequestReserveBase` (`go/internal/reviewhost/review_host_operations.go:213-221`) lacks `CheckinRefusal` (unlike `OperationRequestReserveOverride` at `:204-206`), allowing `set_baseline` to clear an armed round-3 pause without now losing declined findings.

## Validation and Acceptance

1. `go/internal/core/assets/instructions/review_rubric.md` drops `[P3]` (and adds `"Do not report nice-to-have improvements."`), tightens guidelines 4 (`line 15`) and 7 (`line 18`), removes conflicting `suggestion`-block bullets (`lines 42-44`), and preserves `Repository Rule Attribution` (`lines 46-52`). `.agents/docs/review-calibration-evaluation.md:9-15` removes `P3`. All instruction and mailbox golden tests pass across `./internal/worker`, `./internal/workerstaging`, `./internal/core`, `./internal/review`, and `./internal/reviewhost`.
2. Saving Settings when `saved.Review.IsPush() && !saved.Subagents.OracleConfigured()` succeeds and returns the localized default-setting warning via `client.ReviewWithoutOracleWarning` in both the TUI saved notice (computed from `update.config`, not lagging `c.controller.Config`) and HTTP `POST /api/v1/settings/save`'s `warnings` array (rendered in Web notice text and an `'info'` toast), omitting `warnings` when either condition is false. `go -C go/scripts/l10ncheck run . ../..` passes cleanly, `go/internal/server/data/web/dist` matches `web/`, and `tests/e2e/web` unit and deterministic Playwright tests pass.
3. `TurnReviewSeed` omits `previous_heads` when empty and decodes legacy snapshots lacking it. `openReview` populates immutable `PreviousHeads[root]` only when `chain.Round > 0`, the root did not land, and `LastHeadCommit` differs from both `BaseCommit` and `HeadCommit`. `ReviewPrompt` prints the orientation-only hash line with `shellQuote(root)`, accurately describes `baseline -> captured` as the full unreviewed range, reminds incremental reviews to inspect `git log --oneline`, does not instruct reviewers to verify prior findings, and discloses that decision responses quote the agent-written card. `SeedFromSession` appends delivered `IsDecisionResponse()` receipts chronologically, ignores non-decision mailbox items, keeps `task` on the latest real user prompt, and falls back to the latest decision response when `task == ""`.
4. `OperationRequestFinishBase` calls `TurnReviewState.ResetReviewRounds(root)`: existing chain rows zero `Round`, `CheckedInRound`, `CheckinDecisionID`, `CheckinTarget`, and `LastCountedArmed` while keeping `LastHeadCommit`, `LastCountedReviewID`, and `DeclinedFindings`; clean review and landing of `LastHeadCommit` on remote default still clear both. Best-effort flat `slog.Info` calls emit `push review completed` (with pre-reset round ordinal), `push review reviewer`, and `push review overridden` after durable persistence succeeds.
5. `go/scripts/build.sh`, `go/scripts/sumcheck`, `golangci-lint run ./...`, `l10ncheck`, touched Go package tests, and web build/unit/deterministic Playwright suites pass, and `mj-review` passes before pushing to `origin/master`.

## Idempotence and Recovery

Every edit is additive or a scoped copy/behavior change with zero SQLite schema migration and zero worker wire-protocol bump. Stored `TurnReviewSeed` rows lacking `previous_heads` decode with a `nil` map, zero-round `ReviewChainState` rows keep `IsArmed() == false` and are overwritten to round 1 on the next counted findings round, and `settingsDocument.warnings` is omitted when empty. Rolling back any change reverts cleanly via `git revert` on `master` without touching stored SQLite databases or live `mj-worker` processes.

## Artifacts and Notes

Localized warning string (`client.ReviewWithoutOracleWarning`):

    Before-push review is enabled by default without a [[subagents.oracle]] model, so review check-in pauses will skip the oracle second opinion (individual sessions can override either setting).

Localized `[[subagents.oracle]]` help string (`go/internal/client/settings_schema.go:1292`):

    Optional. Read-only advisor for hard questions, and consulted for a second opinion when before-push review pauses at a check-in.

Context-general additions to `oracleInstructions` (`go/internal/core/session_instructions.go:242`):

    Give rejected alternatives and simpler shapes—including reusing an existing mechanism or dropping unnecessary scope—a fair check against the code, and name the cheapest check that would falsify any critical unverified assumption.

    If later messages bring new evidence that undercuts an earlier answer of yours, revise your position explicitly.

Branch-neutral addition to `options` inside `go/internal/core/mailbox.go:999`:

    Say why your recommendation beats the strongest alternative after checking it against the code, and name what it gives up. If `ask_oracle` is available, consult it on your recommendation and the strongest alternative, and add its verdict to the check-in in one line (`Oracle: agree | conditional | flip — <reason>`).

Orientation-only line rendered by `repositoriesSection` (`go/internal/review/lanes.go`):

    Previous round's head: <hash> (orientation only: `git -C <quoted-root> diff <hash> <captured-tree>` shows what changed since that round and may include history merged in since; the review scope is still baseline tree to captured tree)

## Interfaces and Dependencies

No new Go dependencies, Go packages, or npm packages are introduced. Reuse standard library `log/slog` and `slices`, plus existing `core.ReviewConfig.IsPush()`, `core.SubagentConfig.OracleConfigured()`, `core.MailboxEvent.IsDecisionResponse()`, `core.MailboxEvent.MessageText()`, and `go/internal/l10n`.

In `go/internal/core/config.go`:

    func (c *Config) ReviewWithoutOracle() bool

In `go/internal/client/settings_schema.go`:

    func ReviewWithoutOracleWarning(loc l10n.Localizer) string

In `go/internal/tui/setup_results.go`:

    func (d *DashboardState) SetupSaved(generation uint64, config core.Config, reviewWithoutOracle bool, err error)

In `go/internal/server/server_settings.go`:

    Warnings []string `json:"warnings,omitempty"`

In `web/src/api/types.ts`:

    warnings?: string[];

In `go/internal/core/review_driver.go` (field on `TurnReviewSeed` and its `MarshalJSON` anonymous output struct, immutable after construction):

    PreviousHeads map[string]string `json:"previous_heads,omitempty"`

In `go/internal/review/lanes.go` (field on `RepositoryCapture`):

    PreviousHead *string

In `go/internal/core/storage.go` (method on `*TurnReviewState`):

    func (s *TurnReviewState) ResetReviewRounds(root string)

In `go/internal/reviewhost/review_host_dispatch.go`:

    func logPushReviewCompleted(sessionID string, reviewID string, slot *ReviewSlot, verdict core.ReviewVerdict, chains map[string]core.ReviewChainState, deliveredChains map[string]core.ReviewChainState, loggedRounds map[string]int)

## Revision Note

- 2026-12-10: Revised after MJ Advisor conditional approval at `391a1fbb2` (all 32 items addressed): swapped `set_baseline` from pinning `LastHeadCommit = base.Commit` to in-place `TurnReviewState.ResetReviewRounds(root)` and tracked `OperationRequestReserveBase` lacking `CheckinRefusal` for a follow-up GitHub issue; changed review/override telemetry to best-effort flat `slog.Info` events with pre-reset `chain_round` ordinals, positional `slot.Reviewers` mapping, and no `slog.SetDefault` unit test; tightened `PreviousHeads` eligibility to `chain.Round > 0` decided once in `openReview`, adopted `shellQuote(root)` two-arg diff wording noting synthesized baseline trees, unpacked `(string, bool)` from `MessageText()`, fell back `task` to the *latest* decision response, and documented quoted agent-written card context; switched oracle settings warning to `saved.Review.IsPush() && !saved.Subagents.OracleConfigured()` on every successful save (dropping `previous`/`page` diff gating), fixed TUI config lag via `update.config.ReviewWithoutOracle()`, routed new interface copy through `go/internal/l10n` with catalog updates, added default-setting phrasing, used `'info'` toast, and added `tests/e2e/web` validation; added the four extra rubric-embedding goldens (`./internal/workerstaging`), refined the armed check-in footer to be branch-neutral, synced `.agents/docs/review-calibration-evaluation.md`, dropped `"(P3)"` mention from the prohibition, left `Repository Rule Attribution` untouched, made pre-existing issue filing safe for unauthenticated/fork sessions; aligned tests with `AGENTS.md` `"Which tests to add"` and merged Slices C and D into one worker (3 workers total); removed all inline drafting asides.
- 2026-12-10: Per explicit user decision on round-3 check-in card (`drop l10n`), reverted the `l10n` wrappers from `settings_schema.go`, `server_settings.go`, and `setup_results.go` (exporting plain-English `const client.ReviewWithoutOracleWarning`) and restored `go/internal/l10n/catalogs/*.json` to `origin/master` so the new strings match the surrounding unmigrated Settings files cleanly.
