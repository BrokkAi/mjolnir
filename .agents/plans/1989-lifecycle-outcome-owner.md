# Lifecycle operations record how they ended, so real failures log at ERROR (#1989)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md` in the repository root and must be maintained in accordance with that file.


## Purpose / Big Picture

When a session operation such as create, resume, move, suspend or close really fails, the daemon logs "lifecycle operation failed" at WARN, in the same line it uses when a person cancelled the operation or the daemon stopped in the middle of it. A search of the daemon log for ERROR therefore misses the most common real failures, and the planned error reporting (`.agents/plans/sentry-error-reporting.md`) would miss them too.

After this change the daemon decides in one place how each operation ended: it succeeded, it failed (keeping the original error), it was cancelled (by a person, by newer work that superseded it, or by a close or destroy), or it was stopped because the daemon exited. A real failure logs at ERROR with its reference ID. A cancellation logs at DEBUG. An operation stopped by daemon exit logs at INFO. A failure in the steps after the work (cleanup, releasing the restart intent, reloading the controller) is logged as its own ERROR, "lifecycle follow-up failed", without changing the ending. What the caller receives, what the store records and what notices say do not change, except that they now come from the same decided ending.

To see it: on a test instance, create a session on an SSH target that refuses connections and the daemon log shows `ERROR lifecycle operation failed ... reference=lifecycle-...`; cancel a slow resume from the dashboard and the log shows no WARN or ERROR for it.


## Progress

- [x] (2026-12-11 19:00Z) Research: the current control, every writer and reader of the outcome, the races that defeated a log-site-only fix, and the existing tests.
- [x] (2026-12-11 20:30Z) Oracle reviews: approved with changes after the third round; this revision applies them.
- [ ] Milestone 1: one shared, lock-serialized ending record in `LifecycleControl`, with the transitions below, and the existing behavior unchanged (all existing lifecycle tests pass).
- [ ] Milestone 2: writers use the new transitions (publication failure, the watchdog, shutdown, Move) and readers use the ending (log levels, launch summary, notices).
- [ ] Milestone 3: ordering tests for the races, and a check on a test instance.


## Surprises & Discoveries

- Observation: the phone action publisher asks for cancellation before it sends its real publication error, so the control records a cancellation for what is a failure.
  Evidence: `go/internal/daemon/server_runtime_run.go:711-741`.

- Observation: `GrantCommit` stops later cancellation but does not mean success: after it, `RunCreate` still calls `MarkWorkerConnected`, `store.Require` and `FinishWorkerRestart`, each of which can fail.
  Evidence: `go/internal/controller/controller_provisioning.go:330-344`.

- Observation: daemon stop and upgrade handoff cancel lifecycle work through the same token, which carries no cause, and stop also drains the upgrade gate, so nothing at the operation can tell them apart reliably. An upgrade attempt can also lapse after work yielded to it.
  Evidence: `go/internal/daemon/daemon_actions.go:18-24,60-80`, `go/internal/daemon/daemon_serve.go:24-45,129-165`, `go/internal/core/upgrade.go:31-34,510-524`.

- Observation: after the work returns, several steps can still change the caller's result: releasing the restart or upgrade intent, the pending-upgrade success override, the handoff transform, and `ReloadController`, which can turn success into failure.
  Evidence: `go/internal/daemon/daemon_lifecycle.go:960-1029`.


## Decision Log

- Decision: one record, behind one shared pointer and one lock, owns both the commit state (open or committed) and the ending. Commit and ending are two fields of one state machine, not two owners.
  Rationale: AGENTS.md "Concurrency": one owner per fact, one serialized decision point. The log-site-only fix failed three review rounds because three different places each inferred the ending from their own signals.
  Date/Author: 2026-12-11, planning session.

- Decision: the ending is decided once, by the first transition that claims it; a later transition never replaces it. A failure after the ending (cleanup, intent release, reload) is kept as a separate "secondary failure" on the sealed result.
  Rationale: a single enum cannot represent "cancelled, and then cleanup failed", and dropping the cleanup failure would hide a real problem.
  Date/Author: 2026-12-11, planning session.

- Decision: stop and handoff are one ending, "stopped by daemon exit", logged at INFO. The launch summary's outcome for it stays `stopped_by_shutdown`.
  Rationale: the goal is that real failures are ERROR and expected endings are not; both kinds of exit are expected. Telling them apart needs a reason passed from every exit initiator (stop action, upgrade action, signals, idle exit, owner exit, service errors) through reply-first acknowledgement and every interruption path, and an upgrade attempt can lapse. That is a separate change with no effect on log levels; file an issue for it if the distinction is wanted.
  Date/Author: 2026-12-11, planning session.

- Decision: the existing rules for which operations a daemon exit may interrupt stay exactly as they are, in `activeLifecycle.interruptForShutdown`. Every shutdown caller goes through one transition, `RequestShutdown(mode)`, which records the ending as part of accepting and delivers the signalling mode the caller uses today.
  Rationale: those rules protect create rollback, committed creates and retiring upgrades; changing them is out of scope and risky. Recording in the same transition that accepts the signal means no shutdown path can signal without recording (oracle review: the drain refusal in `runAdmittedCreate` and the phone shutdown path bypass `interruptForShutdown`).
  Date/Author: 2026-12-11, planning session; revised after the oracle's second review.

- Decision: the ending is settled when the work returns (`Settle`), before intent release and controller reload, and the result is sealed once afterwards (`Seal`).
  Rationale: otherwise a cancel arriving while the reload runs could replace a typed failure the work already returned (oracle review).
  Date/Author: 2026-12-11, planning session.


## Outcomes & Retrospective

Nothing implemented yet.


## Context and Orientation

The daemon is the long-running Mjolnir process (`mj daemon-run`, code in `go/internal/daemon` over `go/internal/controller`). It runs "lifecycle operations" on sessions: create, resume, unpark, move, suspend, restart, close, destroy and others. `go/internal/daemon/daemon_lifecycle.go` schedules and runs them; `go/internal/daemon/daemon.go` defines the control objects.

`LifecycleControl` (`daemon.go:72-101`) is a small handle copied by value; its copies share state through pointers: an atomic state word (open, cancelled, committed, cancelled-for-shutdown), an atomic executor flag that the work polls, a lock-protected cause string, and a shutdown context with its cancel function. `NewLifecycleControl` creates it; a zero value is not usable. `GrantCommit` (`daemon.go:120-166`) moves open to committed, after which a person can no longer cancel. `RequestCancel` moves open to cancelled, records the cause and sets the executor flag (`daemon.go:110-136`). `activeLifecycle` (`daemon.go:689-883`) wraps a running operation with a phase (executing, cancelling, moving destination, completion) that decides which requests are allowed, and `interruptForShutdown` (`daemon.go:853-883`) applies these rules when the daemon exits: a retiring upgrade container is always interrupted; otherwise if the phase allows cancellation the operation is cancelled for shutdown; if it was already cancelled and is still running, only non-create cleanup is interrupted; if it is committed, only non-create executing work or a move's destination phase is interrupted; otherwise nothing is signalled. An unpublished create rolls back on shutdown, while a published but uncommitted create keeps its intent so the next daemon replays it (`daemon_create.go:1117-1124`).

Who cancels today. The dashboard (`daemon_views.go:136`) and phone actions (`server_runtime_actions.go:42`, `server_runtime_phone_actions.go:317-320`) cancel for a person. Automated paths use the same call: a person superseding automatic work (`daemon_lifecycle.go:399`), close superseding automatic work (`daemon_close.go:1232`), destroy preemption and its timeout (`daemon_resume.go:1420,1448`). `runAdmittedCreate` (`daemon_create.go:1048`, cancellation at 1086-1098 and 1120-1141) cancels its own control to make creation roll back after a publication failure, and the phone action publisher does the same before sending the real error (`server_runtime_run.go:711-741`). The create and unpark watchdog (`daemon_views.go:714-812`) checks progress and calls `requestCancel` when a create stalls; if the operation is already committed the claim fails and no stall is reported.

How the outcome is read today. `execute` (`daemon_lifecycle.go:1280-1359`) joins the work and, if the watchdog reported a stall, prefers the stall over the work's own error, then converts the error to text with `lifecycleFailureOf` (`daemon.go:936-965`), which keeps only a trusted refusal and reason; `intoError` (`daemon.go:975-986`) rebuilds an error without the original cause. `run` (`daemon_lifecycle.go:960-1183`) then releases restart or upgrade intent (which can fail), applies the pending-upgrade override, transforms the result for handoff, reloads the controller (which can fail), computes `failed` from the result and `handedOff` from whether the shutdown signal fired, settles unfinished provisioning and records accepted failures (`recordLifecycleFailure`, `daemon_state.go:853-872`, which stores the public message and reference through `RecordFailedClose`), writes the launch summary "session launch finished" at INFO (`:1072-1088`), logs "lifecycle operation failed" (`:1092-1118`: handoff INFO, suspend refusal before acceptance INFO, other refusals before acceptance DEBUG, archive failure DEBUG because the archive batch reports it, everything else WARN), enqueues failure notices (`:1120-1129`, durable, delivered later at `:1163-1202`) and publishes the result under the runtime owner (`:1173-1183`). Each operation has a reference ID from `core.NewCommandID("lifecycle")` (`:619-627`) shown to the user and logged with the full cause.

Move. `daemon_session_move.go:662-690` converts a failed lifecycle error into `MoveOutcome{Outcome: "failed"}` with a nil Go error for its synchronous caller, and the lifecycle result for a move can itself hold a failed `MoveOutcome` with a nil outer error (`daemon_lifecycle.go:1122-1129`; the public sentence is set in `go/internal/controller/controller_move_session_finish.go:323-340`). A move cancelled before its foreground admission returns `Done` with a nil error (`daemon_lifecycle.go:947-955`), and pending prompts are restored differently for an error and a cancellation (`:1130-1158`).

Cancellation errors. `core.ErrOperationCancelled` (`go/internal/core/targets.go:2538-2571`) is wrapped by the core executor's "operation cancelled while ..." errors; the token-based variant also unwraps to `context.Canceled`. Some cancellation observations are plain `errors.New` strings (`daemon_create.go:1109,1155`).


## Plan of Work

### Milestone 1: the shared ending record

In `go/internal/daemon/daemon.go`, add a struct `lifecycleState` allocated once by `NewLifecycleControl` and referenced by pointer from every copy of `LifecycleControl` (never put the mutex or the ending in the copied handle). It holds a mutex, `committed bool`, `ending *lifecycleEnding`, `cleanupInterrupted bool`, `sealed bool`, and the existing cause string. Keep the executor flag and the shutdown context; they remain the signals the work reads, but every write to them happens inside a transition, after that transition's decision, and nothing reads them to decide the outcome. Replace the atomic state word with reads under the mutex; keep the existing method names and behavior so all current tests pass unchanged at the end of this milestone.

`lifecycleEnding` holds `kind` (succeeded, failed, cancelled, stopped), `err error` (failed: the original typed error, never flattened text), `initiator` (cancelled: person, superseded, close, destroy) and `cause string` (cancelled: the text shown today).

Every transition takes the mutex once, decides, records, and returns which signals to deliver; the caller delivers them exactly as the code does today. No transition is a second decision made after another one signalled.

`RequestCancel(initiator, cause)`: accepted when not committed, no ending and not sealed. It records cancelled with the initiator and cause and returns "signal cancellation". The phase check and phase update in `activeLifecycle.cancelWith` (`daemon.go:804-824`) stay where they are and wrap this call. Existing callers pass their initiator.

`GrantCommit()`: accepted when not committed, no ending and not sealed; sets committed. Unchanged otherwise.

`Fail(err) bool`: accepted when there is no ending and it is not sealed, committed or not. Records failed with the original error; commit is unchanged; returns no signal. Call it at the first point where a failure is final: after any retry of that step gave up, and before failure-driven cleanup starts.

`FailAndCancel(err) bool`: as `Fail`, and when it wins it also returns "signal cancellation" so the work rolls back. Used for publication failures. When a person's cancel already won it returns false and records nothing; the caller still delivers its error as today.

`ClaimStall(err) bool`: for the watchdog, called through `activeLifecycle.cancelWith` so the phase check and update apply. Accepted only when not committed, no ending and not sealed. Records failed with the stall error and returns "signal cancellation". When it returns false the watchdog reports no stall, as it already does for a committed operation.

Shutdown. Every place that stops lifecycle work because the daemon is exiting calls one transition, `RequestShutdown(mode)`, where the caller passes the signalling it uses today: `shutdownCancelOpen` (today's `cancelForShutdown`, `daemon.go:114-135`: accepted only for open work), `shutdownInterruptCleanup` (work already cancelled and still running, non-create: shutdown token only), `shutdownInterruptCommitted` (committed work that `interruptForShutdown` deems interruptible: both signals), and `shutdownOrdinaryCancel` (the phone shutdown path for kinds other than create and resume, `server_runtime_phone_actions.go:309-315`, which uses ordinary cancellation today). Under the lock the transition checks the mode's existing precondition, records the ending stopped when there is none, sets `cleanupInterrupted` for `shutdownInterruptCleanup` (keeping the ending cancelled), and returns exactly the signals that mode delivers today; the caller delivers them and keeps its phase transitions. `activeLifecycle.interruptForShutdown` (`daemon.go:853-883`) keeps choosing the mode by phase and kind, and still chooses nothing for a committed create, which must finish. The drain refusal of commit admission in `runAdmittedCreate` (`daemon_create.go:1105`) and the phone shutdown before a phone create or resume has finished (`server_runtime_phone_actions.go:309-315`) call it with the mode they use today, so they record stopped too.

`Settle(err error, value lifecycleValue) lifecycleEnding`: called by `execute` at the moment the work returns, before the error is flattened by `lifecycleFailureOf` and before any post-work step, and in the two branches of `run` that never enter `execute` (`daemon_lifecycle.go:950-969`): a foreground admission failure settles its original error before it is flattened, and a Move cancelled before admission settles its `Done` value. With no ending it records succeeded for a nil error and a value that is not a failed Move, failed with the original typed error for a non-nil error, failed for a Move value whose outcome is failed (keeping the value, its `PublicError`, recovery and identifiers), and cancelled for a Move that returned `Done` because it was cancelled before admission. With an ending it keeps it. From this point a late cancel or daemon exit cannot replace the ending, even while intent release or the controller reload is still running.

`Seal(result, secondary error) lifecycleOutcome`: called exactly once in `run`, after intent release, the pending-upgrade override, the handoff transform, `ReloadController` and the test hook at `daemon_lifecycle.go:1067-1071` (move the hook before this call), and before any reader. It requires that `Settle` already ran (every path to `Seal` settles; a missing settlement is a programming error that tests catch). It attaches the secondary failure, the error from those post-work steps when there is one, unless that error is entirely the expected result of an interrupted cleanup: `cleanupInterrupted` is set, the error comes from the cleanup that was interrupted, and every constituent error (walking `Unwrap() error` and `Unwrap() []error` down to the leaves) matches `core.ErrOperationCancelled` or `context.Canceled`. When a joined error mixes such a cancellation with another failure, for example `errors.Join(context.Canceled, fs.ErrPermission)`, the ending stays as it was and the other failure is the secondary failure, logged at ERROR. A cancellation error from anything other than the interrupted cleanup is a real secondary failure. It seals the record and returns a snapshot holding the ending, the commit state, `cleanupInterrupted`, the final caller result (computed as today) and the secondary failure. Later transitions refuse.

The caller's result for a failed ending is built from the ending's error, so a stall the watchdog claimed first stays the stall in what the caller sees, instead of the executor's later cancellation error.

Milestone 1 acceptance: `go/scripts/go-dev test ./internal/daemon -count=1` passes with no test changes; the record decides the ending, but nothing reads it yet.

### Milestone 2: writers and readers

Writers. In `runAdmittedCreate`, replace `RequestCancel("session publication failed")` with `FailAndCancel(publicationErr)`. In `server_runtime_run.go:711-741`, call `FailAndCancel` with the actual publication error before resolving the action instead of `requestCancel`; when no lifecycle control is attached, the action's own flag is still set as today. The receiver's "session creation cancelled before publication" error is the observation of that cancellation, not a new failure. In the controller's `RunCreate` (`go/internal/controller/controller_provisioning.go:330-358`), when a failure is final before its cleanup starts, call `Fail` with it through a small callback passed in the existing create inputs, so the controller does not depend on the daemon's type. In the watchdog (`daemon_views.go:751-812`), use `ClaimStall` and report a stall only when it returns true. In `execute`, call `Settle` when the work returns and remove the preference of the stall over the work's error; the record already decided which came first.

`cancelledRestartReleasesIntent` (`daemon.go:843-852`) reads `cleanupInterrupted` from the record instead of the executor's signals, keeping today's behavior: a cancelled restart keeps its intent for the next daemon when its cleanup was interrupted.

Readers. In `run`, call `Seal` and derive everything after it from the snapshot: whether to settle provisioning and record the failure (today's conditions, now read from the snapshot), the launch summary outcome (succeeded, failed, cancelled, stopped_by_shutdown), the failure notices, and the log level. Failed logs "lifecycle operation failed" at ERROR with `reference`, `session_id`, `kind` and `error`; cancelled logs it at DEBUG with `initiator`; stopped logs "lifecycle operation stopped by daemon exit" at INFO; refusals before acceptance keep INFO for suspend and DEBUG otherwise; the archive batch keeps DEBUG. A secondary failure logs "lifecycle follow-up failed" at ERROR with `reference`, `session_id` and `error`. The caller's result and the durable state follow today's rules for each operation; log severity does not change them. Remove the `handedOff` computation from `StoppedForShutdown` and the reads of the cancelled flag that decided outcome. Reword the one log that calls every exit a "replacement daemon" to say "daemon exit".

### Milestone 3: ordering tests and a live check

Add tests that drive the real lifecycle path with the existing barrier helpers (see `daemon_tests_create_watchdog_test.go` and `daemon_tests_lifecycle_control_test.go`) and assert the caller's result, the durable state and the log level, not just the log. They are category 4 in AGENTS.md "Which tests to add" (ordering, cancellation timing, partial failure). Each must fail on master and pass after:

- Publication failure, then rollback, then the watchdog's stall check: the caller receives the publication error with its reference, no session row remains for the unpublished session, the log has ERROR with that reference, and no stall is reported.
- The phone publisher's real publication error is recorded as a failure; a person's cancel that won before it stays a cancellation.
- A create failure that is final before cleanup, followed by a stall during cleanup: the first failure is kept.
- A stall claimed first, then the work returns a cancellation error: the caller sees the stall, logged at ERROR.
- A typed failure of a non-create operation, then a cancel and then a daemon exit while `ReloadController` is blocked: the ending stays failed at ERROR with the original error.
- A person's cancel, then a daemon exit during cleanup: the ending stays cancelled at DEBUG, the cleanup interruption is not a secondary failure, and a cancelled restart keeps its intent for the next daemon.
- Phone shutdown before a phone create has finished, and the drain refusing commit admission in `runAdmittedCreate`, each before the active-lifecycle sweep: the ending is stopped at INFO; a person's cancel racing that shutdown leaves exactly one of the two endings.
- Daemon exit with a committed phone create and a committed interruptible operation running at the same time: the create is not signalled and finishes with its own ending; the other is interrupted and ends stopped.
- A foreground admission refusal followed by a cancel while the controller reload runs: one settled ending, the refusal, at its existing level.
- A cleanup interrupted by shutdown that returns `errors.Join(context.Canceled, fs.ErrPermission)`: the ending stays cancelled and the permission failure is logged as "lifecycle follow-up failed" at ERROR.
- A committed create whose `FinishWorkerRestart` fails: ERROR, and commit and durable recovery state as today.
- A Move whose returned value is failed with a nil error: ERROR, and the caller receives the same `MoveOutcome` and `PublicError` as today.
- A cancelled restart whose intent release then fails for a reason other than the interruption: the ending is cancelled and "lifecycle follow-up failed" is logged at ERROR.
- A published, uncommitted create stopped by daemon exit keeps its intent and is replayed by the next daemon in an isolated instance, as today; an unpublished one is not.

Keep green: `daemon_tests_lifecycle_control_test.go`, `daemon_tests_create_watchdog_test.go`, `daemon_tests_create_test.go`, `daemon_session_move_admission_test.go`, `daemon_resume_test.go`, `daemon_tests_lifecycle_registry_test.go`, `daemon_tests_lifecycle_plumbing_test.go`, `daemon_tests_container_upgrade_test.go`.

Live check on a test instance (see Concrete Steps).


## Concrete Steps

From the repository root:

    go/scripts/go-dev build ./...
    go/scripts/go-dev test ./internal/daemon -run 'Lifecycle|Watchdog|Create|Move|Resume|Upgrade' -count=1
    go/scripts/go-dev test ./internal/controller -run 'Provision|Move' -count=1
    go/scripts/go-dev vet ./internal/daemon ./internal/controller
    gofmt -l go/internal/daemon go/internal/controller
    (cd go && golangci-lint run ./internal/daemon/... ./internal/controller/...)
    (cd go && GOOS=darwin go vet ./internal/daemon && GOOS=windows go vet ./internal/daemon)

Run tests outside a restricted sandbox (they use loopback sockets). Check that each filter ran tests.

Live check with a development build and a named instance:

    go/scripts/build.sh
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance lifecycle-test daemon status

Add an SSH target whose host is `127.0.0.1` with a port nothing listens on, create a session on it, and look in the instance's newest `logs/mj-daemon-*.log` for `ERROR` and `lifecycle operation failed`. Start a resume of a session on a slow target and cancel it from the dashboard; the log has no WARN or ERROR for it. Stop the daemon with `mj --instance lifecycle-test daemon stop` (same `env -u` prefix) and confirm its PID exited.


## Validation and Acceptance

All existing daemon and controller tests pass. The new ordering tests fail on master and pass after the change. On the test instance, a failed create logs one ERROR line with its reference ID, and the reference in the error the dashboard shows matches it. A cancelled operation logs no WARN or ERROR. The launch summary for a create stopped by `daemon stop` says `outcome=stopped_by_shutdown`. Then close #1989.


## Idempotence and Recovery

The change has no stored format or protocol changes, so it can be reverted by reverting the commits. Milestone 1 changes no behavior and can land alone.


## Artifacts and Notes

The research behind this plan: the lifecycle reports from the planning session, summarized in Context and Orientation. Issue #1989 has the original problem statement.


## Interfaces and Dependencies

In `go/internal/daemon/daemon.go`:

    type lifecycleEndingKind int // endingSucceeded, endingFailed, endingCancelled, endingStopped
    type cancelInitiator int     // initiatorPerson, initiatorSuperseded, initiatorClose, initiatorDestroy
    type lifecycleEnding struct {
        kind      lifecycleEndingKind
        err       error
        initiator cancelInitiator
        cause     string
    }
    type lifecycleOutcome struct {
        ending             lifecycleEnding
        committed          bool
        cleanupInterrupted bool
        result             lifecycleResult // the caller's result, as computed today
        secondary          error
    }
    func (c LifecycleControl) RequestCancel(initiator cancelInitiator, cause string) bool
    func (c LifecycleControl) Fail(err error) bool
    func (c LifecycleControl) FailAndCancel(err error) bool
    func (c LifecycleControl) ClaimStall(err error) bool
    type shutdownMode int // shutdownCancelOpen, shutdownInterruptCleanup, shutdownInterruptCommitted, shutdownOrdinaryCancel
    func (c LifecycleControl) RequestShutdown(mode shutdownMode) shutdownSignals
    func (c LifecycleControl) Settle(err error, value lifecycleValue) lifecycleEnding
    func (c LifecycleControl) Seal(result lifecycleResult, secondary error) lifecycleOutcome

Names may change during implementation. These rules may not: one lock-guarded record behind one pointer owns commit, ending and cleanup interruption; each transition decides under the lock and then its caller delivers the signals it returned; `Settle` runs when the work returns, before post-work steps; `Seal` runs once before every reader. No new dependencies.


Revision note (2026-12-11, after the oracle's second review): all shutdown callers go through one `RequestShutdown` transition that records the ending as part of accepting (this covers the drain refusal in `runAdmittedCreate` and the phone shutdown path); the watchdog claim goes through `activeLifecycle.cancelWith`; the ending is settled when the work returns, before intent release and reload, and sealed once later, so a late cancel cannot replace a typed failure; `cleanupInterrupted` is kept as its own fact for the restart-intent rule; secondary cancellation errors are expected only from the interrupted cleanup; the publication test names what survives (the caller's error and reference, no session row); the result-changing test hook moves before sealing.

Revision note (2026-12-11, after the oracle's third review, which approved with changes): `RequestShutdown` takes the signalling mode each caller uses today, so a committed create is never interrupted and the phone path keeps ordinary cancellation; the two branches of `run` that skip `execute` settle their ending; a secondary error is treated as the expected result of an interrupted cleanup only when every constituent error is a cancellation, so a joined permission failure is still reported. Tests added for each.
