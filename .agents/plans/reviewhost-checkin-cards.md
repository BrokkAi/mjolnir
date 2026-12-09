# Reviewhost-Owned Round-3 Check-In Cards (Slice 2, #1890)


This ExecPlan is a living document. Maintain `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` in accordance with `.agents/PLANS.md`.


## Purpose / Big Picture


When a before-push review chain hits three consecutive non-clean rounds (`ReviewCheckinInterval == 3`) on a worktree root `R`, `go/internal/reviewhost` arms a design-fragility pause blocking `request_review` and `override_review` for `R`. Today, the verdict tells a top-level agent to ask the user in chat and end its turn—stopping all independent work until the user notices and replies directly in that session's chat (relying on the attention classifier to surface a ping).

Slice 2 (`#1890`) wires this Round-3 gate directly into Mjolnir's Decision Cards (shipped in Slice 1, `#1889`):

1. When `reviewhost` commits a Round-3 (or Round-6, Round-9, …) non-clean verdict for a **top-level** session on repository root `R`, the daemon/reviewhost upserts a `review_checkin` Decision Card bound strictly to `(session_id, review_root, review_round)` and includes its `decision_id` in the STOP verdict. Managed children/orchestrators keep the `ReviewCheckinTargetParent` (`handback`) path and never open user-facing cards.
2. The STOP verdict, `CheckinRefusal`, and standing review instructions tell top-level sessions to freeze edits to root `R`, enrich the check-in card via `append_decision_context` with their cross-round recurring-findings analysis and recommendation, and **continue independent work** on other worktrees, subagents, or disjoint tasks while waiting—never stopping the whole turn.
3. Answering the card (option or note; `dismiss` is disallowed, and `withdraw_decision` is refused to agents) validates the response first, awaits a durable root-and-round-scoped `reviewhost.RecordRootCheckin(ctx, sessionID, root, round)` save via `PersistAcknowledged`, and only then commits `answered` + enqueues the trusted `SenderUser` mailbox reply. A stale Round-3 card can never disarm Round 6.
4. Direct chat prompts (`RecordSupervisorCheckin`), clean reviews/baselines (`AdvanceReviewBases`), and later superseding rounds reconcile and withdraw stale open `review_checkin` cards automatically. AFK away/back open-card notices exclude `review_checkin` cards so Mjolnir never advises an agent to self-withdraw a Round-3 check-in gate.


## Progress


- [x] (2026-12-09 15:50Z) Claimed `#1890` (`agent-in-progress`) and completed parallel read-only reconnaissance of `go/internal/reviewhost`, `core/storage.go`, `store/database_turn_reviews.go`, `store/database_decisions.go`, `store/database_operator_away.go`, and `tui`/`web` card rendering.
- [x] (2026-12-09 15:56Z) Added shared `DecisionCardKind` (`DecisionCardKindReviewCheckin`), `ReviewRoot`, `ReviewRound`, and `IsReviewCheckin()` contract to `go/internal/core/decision.go`.
- [x] (2026-12-09 16:40Z) Implemented Milestones 1–3: breaking schema `190`, `core` helpers (`ReviewCheckinDecisionID`, `ValidateDecisionResponse`, `ReviewCheckinDefaultOptions`, `TurnReviewState.RecordRootCheckin`, `RecordSupervisorCheckinRoots`, `ReviewVerdictEvidence.CheckinDecisionIDs`, updated STOP footer and standing instructions + golden), `store` CRUD + `RespondReviewCheckinDecision` single atomic transaction + AFK exclusion, and `reviewhost`/`daemon` commit-on-save per-session barrier (`PendingRootCheckins`) for both card responses and supervisor check-ins + subagent `handback` fix.
- [ ] Integrated build/asset verification, before-push review, and push to `origin/master`.


## Surprises & Discoveries


- `core.TurnReviewState.AdvanceReviewBases` deletes `ReviewChains[root]` on a clean review or `set_baseline`, so the same `(session_id, root)` can reach `Round == 3` again in a later chain. Keying the deterministic check-in `decision_id` on `sha256(reviewID + "\x00" + root)` guarantees retry idempotence for the same review while giving a fresh card ID in a later chain.
- `review_host_state.go` already provides `PersistAcknowledged(operation, sessionID)` returning `*async.OneshotReceiver[error]` through the FIFO persistence lane with upgrade admission, so `HostEventRecordRootCheckin` can guarantee SQLite durability of `CheckedInRound` before `store.RespondDecision` commits `answered`.
- `review_host_resolve.go:374` previously hardcoded `ReviewCheckinTargetUser` even for managed children/orchestrators. Consulting `environment.IsSubagent(sessionID)` fixes both child `handback` wording and prevents creating user-facing cards for subagents.
- `database_operator_away.go` sends open-card AFK notices telling the agent to *"proceed with a reversible default and call `withdraw_decision`"*; `review_checkin` cards cannot be withdrawn by the agent and must be excluded from those generic AFK open-card notices.


## Decision Log


- Decision: Make schema `190` breaking (`minimum_compatible_version = 190`), adding `kind`, `review_root`, `review_round`, and `UNIQUE INDEX idx_decision_cards_open_review_gate ON decision_cards(session_id, review_root, review_round) WHERE status = 'open' AND kind = 'review_checkin'`.
  Rationale: An older 189 binary would treat a `review_checkin` row as a regular dismissible/withdrawable card and would not unlock `reviewhost` on answer.
- Decision: Seed `reviewhost`-created check-in cards with three clear immutable default options (`continue`, `redesign`, `subset`) plus the Round-N synthesis as initial Markdown evidence (bounded to leave generous room under `MaxElicitationBytes` for agent appends), and have the agent enrich the card via existing `append_decision_context`.
  Rationale: Preserves Slice 1's immutable-options invariant so the user can even answer immediately before the agent appends its deeper analysis, without adding a new mutation path or `review_root` MCP parameter.
- Decision: Commit the card response (`decision_cards`), trusted mailbox reply (`mailbox_outbox` + recipient state check), and `turn_review_state` unlock in **one atomic SQLite `BEGIN IMMEDIATE` transaction** (`store.RespondReviewCheckinDecision`) executed inside `reviewhost`'s per-session commit-on-save barrier (`PendingRootCheckins`), mutating actor state only after commit (and using the same barrier for `RecordSupervisorCheckin`).
  Rationale: Makes concurrent suspend, conflicting answers, invalid payloads, save failures, and mid-operation crashes structurally impossible instead of narrowing the window with a separate two-snapshot precheck.
- Decision: Persist `CheckinDecisionID` and `CheckinTarget` on `core.ReviewChainState` atomically inside `DeliverReviewVerdict` (and clear them atomically inside `RespondReviewCheckinDecision` / `AdvanceReviewBases`); require an explicit card response to clear card-backed gates (`RecordSupervisorCheckin` clears ONLY non-card-backed gates—pre-190 upgraded gates, handback children, and non-handback children—never withdrawing open check-in cards); commit `set_baseline` state + card withdrawal in one atomic SQLite transaction (`SaveTurnReviewStateAndWithdrawCards`); and branch `CheckinRefusal` truthfully across card-backed, `handback`-parent, direct-user-without-card, and legacy upgraded gates.
  Rationale: Prevents an unrelated chat reply during concurrent work from silently clearing an unanswered Round-3 check-in card, eliminates the remaining two-transaction split on `set_baseline` and supervisor check-in, and ensures upgraded gates and non-handback children (e.g., Kimi) never receive instructions to call tools they lack.


## Concrete Steps & Verification


1. `go/internal/core/`:
   - `decision.go`: `ReviewCheckinDecisionID(reviewID, root string) string`, `ValidateDecisionResponse(c DecisionCard, kind DecisionResponseKind, optionID, note string, resolvedAtMs int64) (MailboxEvent, error)` (rejecting `dismiss` when `c.IsReviewCheckin()`), `ReviewCheckinDefaultOptions()`.
   - `storage.go`: `RecordRootCheckin(root string, round uint32) bool`, `RecordSupervisorCheckinRoots() []string`, `ReviewVerdictEvidence.CheckinDecisionID *string` (`json:"checkin_decision_id,omitempty"`).
   - `mailbox.go`: render `CheckinDecisionID` in `ReviewCheckinTargetUser` STOP footer instructing the agent to freeze root `R`, enrich the card with `append_decision_context`, and continue disjoint work without ending the turn.
   - `session_instructions.go` + `worker/testdata/tests/golden/session-instructions-parent.txt`: align standing Round-3 instructions with card check-ins and continuing disjoint work.
2. `go/internal/store/`:
   - `database.go`, `database_schema.go`, `database_schema_test.go`: breaking schema `190`, `restorePre190ReviewCheckinCards` helper + ledger parity tests.
   - `database_decisions.go`: `UpsertReviewCheckinCard`, `LoadDecisionCard`, `WithdrawReviewCheckinCards`, `WithdrawDecision` refusal on `review_checkin`, `RespondDecision` using `core.ValidateDecisionResponse`.
   - `database_operator_away.go`: exclude `kind = 'review_checkin'` from generic open-card AFK away/back notices.
3. `go/internal/reviewhost/` & `go/internal/daemon/`:
   - `ReviewEnvironment` gains `IsSubagent(sessionID string) (bool, error)`, `UpsertReviewCheckinCard(...)`, `WithdrawReviewCheckinCards(sessionID string, roots []string) error`.
   - `CommitDelivery` creates check-in cards for top-level armed roots before `EnqueueVerdict`, stamps `CheckinDecisionID` on the verdict event, and sets `ReviewCheckinTargetParent` for subagents.
   - `HostEventRecordRootCheckin` + `TurnReviewHost.RecordRootCheckin(ctx, sessionID, root, round) error` awaits `PersistAcknowledged`.
   - `HostEventRecordSupervisorCheckin` and `AdvanceReviewBases` withdraw stale open check-in cards for the cleared roots and trigger runtime revision publication.
   - `RuntimeState.RespondDecision` peeks open `review_checkin` card, validates response, awaits `RecordRootCheckin`, then calls `store.RespondDecision` + `publishRevision()`.
   - `CheckinRefusal` reflects the card-based non-blocking check-in guidance.
4. Tests & checks (from `go/`):
   - Full `core`, `store`, `reviewhost`, `workermcp`, `server -skip TestSettings`, targeted `daemon`, `worker` instruction golden, `gofmt`, `fmacheck`, `vet`, `./scripts/build.sh`.


## Outcomes & Retrospective


*(Updated upon completion.)*
