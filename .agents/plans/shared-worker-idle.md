# Share the worker stop decision

## Purpose / Big Picture

Suspend should agree with Move, parking and upgrades when a session's only remaining process is known to be unnecessary. A user should be able to suspend without interrupting. Live work must still produce a specific refusal. Maintain this plan according to `.agents/PLANS.md`.

## Progress

- [x] (2026-12-15 16:11Z) Reproduced the disagreement on one worker.
- [x] (2026-12-15 17:30Z) Reproduced both disagreements through the reservation requests before modifying production code.
- [x] (2026-12-15 17:35Z) Put stop decisions and typed reasons in core and use them for worker reservations.
- [x] (2026-12-15 17:37Z) Passed focused and wider tests in five packages and lint.
- [x] (2026-12-15 17:38Z) Addressed review feedback about refreshing Antigravity inventory while a separate blocker exists.
- [x] (2026-12-15 17:41Z) Verified the review fix and pushed through `32ba1d9f3` to master after a clean review.

## Surprises & Discoveries

The same Claude fixture reported `idle_is_idle=true` and `1 background command(s)` as its Suspend refusal. The worker counted processes before consulting the shared decision. Earlier fixes for mailbox notices and steering also had to edit that separate list. The replacement request could also proceed during a hook delivery, when a running tool is taking messages from the worker to give to the agent.

Antigravity scans for background tasks outside the worker lock. Returning an unknown inventory as the first reason can therefore lose the initial observation of a user shell or another checkpoint. The shared verdict now reports those first.

## Decision Log

On December 15 the user asked to consolidate. Use one decision with a reason for each blocker. Jev, the worker's classifier for leftover processes, can release a process only while the assessment applies to the current evidence. Use the existing quiet rule for this. Keep the worker in charge of serializing the decision with reserving a checkpoint, the point at which work stops changing for a saved copy.

On December 15 we chose to count messages in delivery and pending messages that start a turn at both fresh reservations. The worker knows the delivery state under the same lock used for the reservation. The public snapshot only names undelivered messages. Move uses the shared verdict on available facts and retains its separate interruption consent and queue handling.

## Outcomes & Retrospective

The two reservation regressions now pass. The shared quiet decision supplies its primary cause and the verdict adds worker and provider blockers. The worker still verifies that the particular reserved checkpoint is valid. Its retry handling depends on command identity and the checkpoint history.

After correcting the order of the Antigravity checks, the focused tests and the five-package lifecycle selection passed again. The pinned linter reported zero issues. The regression covers both a user shell and a held checkpoint when the task inventory is unknown.

## Context and Orientation

The daemon asks the worker to reserve an idle session. The worker owns the relay, which records the session's activity. In `go/internal/core/activity.go`, `QuietAt` decides if work is still running and `IdleFor` adds conditions specific to the operation and provider. The snapshot adapter in `go/internal/core/relay_snapshot.go` extracts activity facts. Move, parking and upgrades already use this decision. In `go/internal/worker/relay_requests.go` Suspend also maintains a long separate list. Non-waking notices can wait in a checkpoint. Mail that starts a turn or is being delivered still owns work.

## Plan of Work

First extend the existing leftover-task fixture in `go/internal/worker/relay_verdict_test.go` to compare admission before and after assessment. Verify that the old code refuses the latter. Then make `IdleFor` produce structured reasons from common facts and explicit operation context. In the worker supply the local facts to both reservation requests and remove the duplicate refusal logic. Preserve same-command retry rules, the provider inventory refresh and the final check that the reserved checkpoint is still valid.

## Concrete Steps

Run from the checkout root. The first command exercises the reproduction. The second covers both consumers and lifecycle checks.

    go/scripts/go-dev test ./internal/worker -run TestAConfidentUnneededJudgment
    go/scripts/go-dev test ./internal/core ./internal/worker ./internal/controller ./internal/sessionruntime ./internal/daemon -run 'Idle|Quiet|ReserveSuspend|Replacement|SafeToMove|SessionTerminal|AConfidentUnneededJudgment|QuotaMove|WorkerUpgrade|Parking|Parked|MovePreserves' -timeout 30m

Run `golangci-lint run ./...` from `go/` using the pin in `mise.toml`. Expect passing packages and zero issues.

## Validation and Acceptance

Test a configured relay through its reservation requests. Verify that a needed task blocks, an unnecessary task permits reservation, new activity invalidates the assessment, and an unrelated barrier or spoiled checkpoint still refuses. Existing tests should cover quiet mail, wake delivery, leased mail, provider readiness and failed startup. Review the commit before pushing.

## Idempotence and Recovery

Tests use isolated temporary state and can be repeated. Retry sandbox-dependent socket tests with normal host access. This change uses the existing relay protocol and stored snapshots. Retry a released Suspend with a new command ID.

## Artifacts and Notes

The original probe used the existing test for a server left running after a Claude turn and reported `background_commands=1 background_needed=false`.

## Interfaces and Dependencies

Keep `core.IdleFor(facts *ActivityFacts, context *IdleContext, nowMs int64) IdleVerdict`. Use the existing `SuspendBusyReason` variants for structured refusals. Derive eligibility and diagnostics from the same blockers. The worker supplies all local observations while holding the relay lock.

Created December 15 to track the shared decision and its regression coverage.

Updated December 15 after testing both reservation paths to record the mailbox disagreement.

Updated December 15 after implementation to describe verdict diagnostics and wider validation.

Updated December 15 to record the ordering required before releasing the lock for an inventory refresh.

Completed December 15 with the verification and publication results.
