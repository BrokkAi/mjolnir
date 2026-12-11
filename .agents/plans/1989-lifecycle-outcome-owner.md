# Real lifecycle failures log at ERROR; cancellations and daemon exits do not (#1989)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md` in the repository root and must be maintained in accordance with that file.


## Purpose / Big Picture

When a session operation such as create, resume, move, suspend or close really fails, the daemon logs "lifecycle operation failed" at WARN, in the same line it uses when a person cancelled the operation. A search of the daemon log for ERROR therefore misses the most common real failures, and the planned error reporting (`.agents/plans/sentry-error-reporting.md`) would miss them too.

After this change a real failure logs "lifecycle operation failed" at ERROR with its reference ID; an operation that ended only because it was cancelled (by a person, by newer work, by a close or destroy) logs "lifecycle operation cancelled" at DEBUG; an operation stopped by daemon exit keeps its existing INFO line. An accepted cancellation with another error logs at INFO; an unresolved Suspend logs at WARN. What the caller receives, what the store records and what notices say do not change.

To see it: on a test instance, create a session on an SSH target that refuses connections and the daemon log shows `ERROR lifecycle operation failed ... reference=lifecycle-...`; cancel a slow resume from the dashboard and the log shows no WARN or ERROR for it.


## Progress

- [x] (2026-12-11) Simplify cancellation severity after review; remove classification-only cleanup compositions and Move cause carrier.

- [x] (2026-12-11 19:00Z) Research and a first design (one ending record with Settle and Seal), reviewed by the oracle over three rounds.
- [x] (2026-12-11 22:00Z) The implementer stopped three times on conflicts between that design and the code (Surprises). Replaced it with the smaller design below, which needs none of the conflicting rules.
- [x] (2026-12-11) Phone publication records the real failure as its cancellation cause; both event-handler orderings are tested.
- [x] Milestone 1: classify failures where they are flattened, add the failure-driven cancel state, and choose the level from the two.
- [x] Milestone 2: ordering tests and the full daemon suite pass. The optional named-instance live check was not run.


## Surprises & Discoveries

- Observation: the phone publisher signals failure cancellation before sending its real publication error. `awaitCreatePublication` can observe that signal first and return `session creation cancelled before publication`; in that interleaving the caller and ERROR log do not contain the publication error, contrary to the phone-publication test requirement. A focused reproducer forced this ordering and observed the cancellation text before the send.
  Evidence: `go/internal/daemon/server_runtime_run.go:719-740`; `go/internal/daemon/daemon_create.go` (`awaitCreatePublication`, `runAdmittedCreate`); `phone-publication-reproducer.log` in the implementer's report directory.

- Observation: cancellation observations also occur in controller paths for Move, cross-harness Resume, checkpointing and sub-agent wake; they were plain errors, so classifying only daemon-side observations would still report ordinary cancellations at ERROR.
  Evidence: `go/internal/controller/controller_move_session_execute.go`, `controller_resume_cross_harness.go`, `controller_lifecycle_origin_delta.go`, and `controller_subagent_park.go`.
- Observation: Resume rollback also converts its original error and cleanup failures to text, and its diagnostic WARN can fire for an ordinary cancellation. Suspend rollback, checkpoint restoration, Move destination cleanup and deferred-cleanup persistence also embed a cleanup error as text beside an unwrapped primary error.
  Evidence: `go/internal/controller/controller_resume_session.go:1767-1820`, `controller_lifecycle.go:718,3649`, `controller_move_session_finish.go:193`, and `go/internal/daemon/daemon_close.go:857-865`.
- Observation: adding `Unwrap() error` to the formerly text-only error returned by `rollbackFailedNewSessionWith` exposes the original startup error to `errors.As`, whereas the old rollback error exposed no cause. `lifecycleFailureOf` uses `core.RefusalOf` and `errors.As` for public refusal/reason classification, so unconditionally unwrapping the primary error can change the caller's public result. Startup explicitly handles refusal errors, so this is not a hypothetical shape excluded by the path.
  Evidence: `go/internal/controller/controller_provisioning.go:193-200,330-358,624-658,1576-1591`; `go/internal/core/refusal.go:144-152`; `go/internal/daemon/daemon.go` (`lifecycleFailureOf`).

- Observation: create rollback flattens the original startup cancellation and any cleanup failure into plain text before returning (`applyFailedNewSessionRollback`). A successful rollback after a typed cancellation therefore has no cancellation leaf, while a failed rollback after cancellation before publication is embedded only in `errorContext.message`, whose sole cause is the publication cancellation. The proposed leaf rule would log the former at ERROR and the latter at DEBUG, despite the intended opposite levels. Distinguishing them requires preserving structured rollback error information; changing only the final log switch cannot recover it.
  Evidence: `go/internal/controller/controller_provisioning.go:330-358,624-658,1576-1591`; `go/internal/daemon/daemon_create.go:1120-1141`; `go/internal/daemon/daemon.go` (`errorContext.Unwrap`).

- Observation: a completed failed container upgrade remains cancellable so its durable intent can be released (`pendingUpgradeFailed`), but a sealed failed ending refuses every later cancellation. The unchanged daemon test `TestFailedContainerPreparationCanBeCancelledAfterResultPublication` failed against the first milestone implementation; the original full suite passed before settlement and sealing were added.
  Evidence: `go/internal/daemon/daemon.go` (`pendingUpgradeFailed`, `isCancellable`, `cancelWith`); `go/internal/daemon/daemon_tests_container_upgrade_test.go:242-290`; milestone test failure captured in the implementer's report directory.

- Observation: the handoff result transforms require `handedOff` before `Seal`, but the plan requires deriving `handedOff` from the sealed snapshot and forbids reading the shutdown signal to decide the outcome. `Seal` is also required to run after those transforms. There is no specified source for that pre-seal decision.
  Evidence: `go/internal/daemon/daemon_lifecycle.go:998-1020` (handoff decision and Cleanup/ArchiveStopped transforms); Milestone 2 Readers and Interfaces and Dependencies.

- Observation: a shutdown-interrupted lifecycle cleanup can run inside `t.work`, before `Settle`, whereas the revised decision limits secondary failures to post-work intent release and reload. The required joined cancellation/permission cleanup test asks for a secondary ERROR, but the work's error cannot be both excluded from secondary failures and reported there.
  Evidence: `go/internal/daemon/daemon_lifecycle.go:1276-1280`; `go/internal/daemon/daemon_restart.go:651-706`.

- Observation: the planned early `Fail(startErr)` and instruction to build the caller's result from the ending's error conflict with preserving the existing create result. `rollbackFailedNewSessionWith` adds the diagnostic path and either the successful rollback disposition or the cleanup failure to the returned error; it can instead return a persistence failure. Replacing that result with `startErr` drops this information.
  Evidence: `go/internal/controller/controller_provisioning.go:330-358,608-658,1576-1591`; `go/internal/daemon/daemon_create.go:1118-1141`.

- Observation: the phone action publisher asks for cancellation before it sends its real publication error, so the control records a cancellation for what is a failure.
  Evidence: `go/internal/daemon/server_runtime_run.go:711-741`.

- Observation: `GrantCommit` stops later cancellation but does not mean success: after it, `RunCreate` still calls `MarkWorkerConnected`, `store.Require` and `FinishWorkerRestart`, each of which can fail.
  Evidence: `go/internal/controller/controller_provisioning.go:330-344`.

- Observation: daemon stop and upgrade handoff cancel lifecycle work through the same token, which carries no cause, and stop also drains the upgrade gate, so nothing at the operation can tell them apart reliably. An upgrade attempt can also lapse after work yielded to it.
  Evidence: `go/internal/daemon/daemon_actions.go:18-24,60-80`, `go/internal/daemon/daemon_serve.go:24-45,129-165`, `go/internal/core/upgrade.go:31-34,510-524`.

- Observation: after the work returns, several steps can still change the caller's result: releasing the restart or upgrade intent, the pending-upgrade success override, the handoff transform, and `ReloadController`, which can turn success into failure.
  Evidence: `go/internal/daemon/daemon_lifecycle.go:960-1029`.


- Observation: the level was wrong for two reasons only: the error's type is lost when `lifecycleFailureOf` flattens it to text, and a failure-driven rollback (publication failure, watchdog stall) is recorded as an ordinary cancel. The watchdog replacing a failure's detail with a stall's changes the text, not the level, because both are failures.
  Evidence: `go/internal/daemon/daemon.go:936-965` (`lifecycleFailureOf`), `daemon.go:114-135` (`cancelAs`), `go/internal/daemon/daemon_lifecycle.go:1092-1118` (the level switch), `daemon_lifecycle.go:1340-1356` (stall detail).


## Decision Log

- Decision: cancelled operations never log ERROR (owner choice after three review rounds); limitation tracked in #2050. Rationale: with no cancel accepted, ERROR no longer depends on how errors are composed, which removes the category every review round found.

- Decision: the phone publisher records the actual publication error as the failure-cancellation cause before signaling; the caller retains the existing result for either publication/cancellation ordering.
  Rationale: the existing race can return the cancellation observation, but `cancel_cause` still preserves the real publication error on the ERROR line without changing coordination or caller behavior.
  Date/Author: 2026-12-11, parent decision.

- Decision: reuse the existing core cancellation error implementation through `core.OperationCancelled` for the plain-text observations across controller and daemon lifecycle paths.
  Rationale: each observation keeps its exact message while exposing the common cancellation sentinel, without duplicating error types.
  Date/Author: 2026-12-11, implementation.
- Decision: preserve classification-only causes in the additional Resume, Suspend, Move and checkpoint cleanup compositions, and log the duplicate Resume diagnostic at DEBUG.
  Rationale: those paths have the same lost-cause and duplicate-warning problem as Create; their caller text and ordinary error chains remain unchanged.
  Date/Author: 2026-12-11, implementation.
- Decision: the cleanup error type exposes classification causes separately and preserves exactly each call site's previous `Unwrap` result, including nil for the formerly text-only create rollback.
  Rationale: exposing that rollback's startup error through ordinary unwrapping would change public refusal and reason detection.
  Date/Author: 2026-12-11, parent decision.

- Decision: replace the ending-record design (Settle, Seal, a transition per writer) with two facts and one decision point. The first fact is computed where the error is flattened: whether every leaf of the error is a cancellation. The second is the control's existing state machine, which gains one state, "cancelled because of a failure". The level switch in `run` combines them.
  Rationale: the implementer stopped three times because the larger design's fixed rules conflicted with existing behavior (handoff transforms run before Seal; failed container upgrades stay cancellable after their result is published; cleanup runs inside the work; rollback diagnostics would have been lost). Each conflict came from making one record own the caller's result as well as the classification. The goal of #1989 is only the classification. Two facts that each have one owner (the flattening function and the control's state) give the right level in every case the reviews raised, change no caller result, and leave the handoff, upgrade and rollback paths untouched.
  Date/Author: 2026-12-11, planning session.

- Decision: cause chains are preserved where diagnostics are composed, using one small error type whose `Unwrap` returns only the primary error and which exposes the cleanup error separately.
  Rationale: the oracle found that the rollback and child cleanup paths reduce a cancellation or a real cleanup failure to text, which made a pure cancel look like a failure and a real failure look like a cancel. Exposing the cleanup error separately, instead of adding it to `Unwrap`, keeps refusal detection and public wording exactly as today.
  Date/Author: 2026-12-11, after the oracle's review of the smaller design.

- Decision: during daemon exit (`handedOff`), every lifecycle error stays on the existing INFO handoff line, even when it is not a pure cancellation. Accepted gap: a real cleanup failure that happens exactly while the daemon exits is logged at INFO with its error text, not at ERROR.
  Rationale: work interrupted by an exit can return errors that do not carry the cancellation sentinel (a killed remote command, a closed connection), so raising ERROR there would produce false errors on every upgrade. A real failure in that window needs a cancel, a daemon exit and a cleanup failure together, and the next daemon resumes from durable state.
  Date/Author: 2026-12-11, after the oracle's review of the smaller design.

- Decision: stop and handoff are not told apart; the existing `handedOff` INFO line stays as it is.
  Rationale: both are expected; telling them apart needs a reason threaded from every exit initiator and does not change any level.
  Date/Author: 2026-12-11, planning session (kept from the first design).


## Outcomes & Retrospective

The owner chose the simplified cancellation policy after review. The full daemon package and focused lifecycle regressions pass; controller Move/Suspend/Provision testing exposed a temporary relay-directory teardown race, recorded in the implementer report. Native, macOS and Windows vet and lint pass. The optional named-instance live check was not run.


## Context and Orientation

The daemon (`mj daemon-run`, `go/internal/daemon` over `go/internal/controller`) runs lifecycle operations on sessions: create, resume, unpark, move, suspend, restart, close, destroy and others. `go/internal/daemon/daemon_lifecycle.go` schedules and runs them.

`LifecycleControl` (`go/internal/daemon/daemon.go` around 60-210) is a handle whose copies share state. Its `state` is an atomic with the values open, cancelled, committed and cancelled-for-shutdown. `RequestCancel(cause)` and `cancelForShutdown()` both go through `cancelAs`, which moves open to a cancelled state with a compare-and-swap, records the cause and sets the executor's `Cancelled` flag; `GrantCommit` moves open to committed. `cancelAccepted()` reports either cancelled state. `interrupt()` and `interruptCancelledCleanup()` stop committed work or a cancel's cleanup when the daemon exits, through the shutdown context; `StoppedForShutdown()` reports that.

Who cancels. The dashboard and phone actions cancel for a person; automated paths use the same `RequestCancel` (a person superseding automatic work, close superseding automatic work, destroy preemption). Two paths use it for a failure: `runAdmittedCreate` (`go/internal/daemon/daemon_create.go` around 1086-1141) cancels its own control to roll back after a publication failure, and the phone action publisher (`go/internal/daemon/server_runtime_run.go:711-741`) does the same before sending its real error. The create and unpark watchdog (`go/internal/daemon/daemon_views.go:714-812`) cancels through `activeLifecycle.cancelWith` when a create stalls, and `execute` then replaces the result with a failure that names the stall (`daemon_lifecycle.go` around 1340-1356).

Flattening. `execute` turns the work's error into a `lifecycleFailure` with `lifecycleFailureOf` (`daemon.go` around 936-965), which keeps only text, a trusted refusal and a reason. Post-work steps in `run` (releasing restart or upgrade intent, reloading the controller) flatten their errors the same way (`daemon_lifecycle.go` around 957 and 989). `lifecycleFailureInternal` builds a failure from text alone (stalls, task deaths).

The level switch in `run` (`daemon_lifecycle.go` around 1092-1118): `handedOff` (derived from `StoppedForShutdown`) logs "lifecycle operation yielded to the replacement daemon" at INFO; a refusal before acceptance logs at INFO for suspend and DEBUG otherwise; the archive batch logs at DEBUG because the batch reports it; everything else logs "lifecycle operation failed" at WARN with `cancel_cause`. The launch summary "session launch finished" (around 1072-1088) labels creates succeeded, failed or stopped_by_shutdown.

Cancellation errors. `core.ErrOperationCancelled` (`go/internal/core/targets.go`) is wrapped by the core executor's cancellation errors; the token-based variant also unwraps to `context.Canceled`. Some cancellation observations on lifecycle paths are plain text, such as "session creation cancelled before publication" (`daemon_create.go` around 1109 and 1155).


## Plan of Work

Keep typed cancellation observations and the control's failure-driven cancel state. Determine cancellation-only by walking the ordinary single and joined error chains. Mark only durably scheduled automatic cleanup retries with `core.ErrRetryScheduled`, preserving their text.

After handoff, refusal and archive cases, log failure-driven cancels at ERROR; scheduled cleanup retries at DEBUG; accepted ordinary cancels at WARN for SuspendPending, DEBUG for cancellation-only errors, and INFO otherwise; cancellation-only daemon shutdown at INFO; all remaining failures at ERROR. Log reload failures at ERROR regardless of the preceding result. A failed Move value uses its public error, never its raw diagnostic. The controller launch and Move diagnostics stay DEBUG. Caller results, notices, durable state and Move wire shape remain unchanged.

Exercise cancellation, mixed errors, failure-driven publication and watchdog cancellation, committed Move shutdown, retry warnings, unresolved Suspend, reload failure after success and failure, and failed Move public text. Run focused tests, the full daemon package, controller Move/Suspend/Provision tests, vet, formatting and lint.


## Concrete Steps

From the repository root:

    go/scripts/go-dev build ./...
    go/scripts/go-dev test ./internal/daemon -run 'Lifecycle|Watchdog|Create|Move|Resume|Upgrade|Cancel' -count=1
    go/scripts/go-dev test ./internal/daemon -count=1
    go/scripts/go-dev vet ./internal/daemon
    gofmt -l go/internal/daemon
    (cd go && golangci-lint run ./internal/daemon/...)
    (cd go && GOOS=darwin go vet ./internal/daemon && GOOS=windows go vet ./internal/daemon)

Run tests outside a restricted sandbox (loopback sockets). Check each filter ran tests.

Live check with a development build and a named instance: `go/scripts/build.sh`, then `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance lifecycle-test daemon status`. Add an SSH target at `127.0.0.1` with a port nothing listens on, create a session on it, and find `ERROR` and `lifecycle operation failed` in the instance's newest `logs/mj-daemon-*.log`. Start a resume of a session on a slow target and cancel it from the dashboard; the log has no WARN or ERROR for it. Stop the daemon with the same `env -u` prefix and `daemon stop`, and confirm its PID exited.


## Validation and Acceptance

All daemon tests pass. The new tests fail on master and pass after. On the test instance, a failed create logs one ERROR line with its reference ID, matching the reference in the error the dashboard shows; a cancelled operation logs no WARN or ERROR. Then close #1989.


## Idempotence and Recovery

No stored format or protocol changes; reverting the commit restores the old behavior.


## Artifacts and Notes

The first design, reviewed by the oracle over three rounds, is in this file's Git history (commit c7fcbb2c2); the implementer's findings that replaced it are in Surprises.


## Interfaces and Dependencies

In `go/internal/daemon/daemon.go`:

    type lifecycleFailure struct { ...; cancellationOnly bool }
    const lifecycleCancelledForFailure uint8 = 4
    func (l *LifecycleControl) RequestCancelForFailure(cause string) bool
    func (l *LifecycleControl) cancelledForFailure() bool

No new dependencies.


Revision note (2026-12-11): replaced the ending-record design with the two-fact design after the implementer found four conflicts between the larger design and existing behavior (see Surprises and the Decision Log).
