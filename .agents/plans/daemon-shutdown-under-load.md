# Drain MJ during a busy upgrade

This living plan follows `.agents/PLANS.md`.


## Purpose / Big Picture

MJ's daemon coordinates sessions. During replacement it has ten seconds after shutdown begins to finish cleanup. On December 18 the old daemon was still writing session updates after eight seconds and exited with status 1. Stop optional work promptly, finish accepted work, and preserve the name of any step that exceeds the deadline.


## Progress

- [x] (2026-12-18 15:02Z) Trace shutdown and distinguish cancellation from waiting.
- [x] (2026-12-18 15:06Z) Signal supervisors early, stop ordinary relay work at durable chunk boundaries and publish each wait before joining.
- [x] (2026-12-18 15:08Z) Run isolated writer, relay, final sync, retirement and daemon handoff tests and vet both packages.
- [x] (2026-12-18 15:12Z) Confirm all three CLI handoff scenarios in isolated instances and verify timer behavior with the virtual clock.
- [x] (2026-12-18 15:15Z) Extend shutdown checks to attachment downloads, subsequent pages and late ordinary live sync requests following review.


## Surprises & Discoveries

Most services already share a cancellation signal. The worker upgrade coordinator closes the session recovery gate only when its turn to join comes. Relay actors can keep scheduling automatic observations until almost the end. MJ's normal log writer queues lines for another goroutine, so an immediate process exit can lose the last one.


## Decision Log

On December 18 Codex chose to use the existing recovery gate and preserve ordered waits. Explicit commands and final synchronization still need the manager, and only the database writer may commit accepted writes. Use the synchronous emergency logger at ten seconds. If that logger or metadata cleanup blocks on the same disk, force exit after one more watchdog interval, within the client stop deadline.


## Outcomes & Retrospective

A blocked SQLite writer in an isolated child produced exit code 1 and named the writer on both stderr and disk. A relay left an event unacknowledged when background admission closed, then caught up on explicit request. The actual production bottleneck remains unknown since its last log line never reached disk. Review found that a page already in flight could start attachment work and that a live sync could enqueue catch-up after shutdown. Check admission before the next page and before downloads. Carry the final flag on the queued request so ordinary work cannot borrow a later final request’s permission to finish.


## Context and Orientation

In `go/internal/daemon/daemon_process_run.go`, RunDaemonProcess owns the single database writer and runDaemonRuntime owns services. The epilogue is the cleanup after the main serving loop. A watchdog in `go/internal/daemon/daemon_process.go` bounds cleanup by forcibly exiting. In `go/internal/sessionruntime/session_manager_actor.go` each actor manages a session's connection to its worker. Its timer polls worker history and writes a local projection, a view that can be recreated from the worker's journal.


## Plan of Work

First signal the independent supervisor tasks before waiting for any service. Suppress automatic polling and ordinary sync on gate closure while allowing explicit commands, final synchronization and orderly retirement. Verify the relay still answers requests. Then publish each shutdown step before it blocks, including closing the database writer. Use the existing emergency log path for an expired watchdog and verify its output in an isolated process.


## Concrete Steps

From the repository root run these commands. The test commands require normal host sockets outside the sandbox.

    go/scripts/go-dev test ./internal/sessionruntime -run 'Shutdown|FinalSync|LiveSync|Retirement|TestSubmittingDoesNotCatchTheProjectionUpUntilAsked' -count=1
    go/scripts/go-dev test ./internal/daemon -run 'Shutdown|Epilogue|Handoff' -count=1
    go/scripts/go-dev test ./cmd/mj -run 'TestAHandoffDoesNotWaitForASessionwikiSyncInFlight|TestEveryClientWaitingOnAHandoffNamesWhatItWaitsFor|TestADaemonThatDiesDuringTheHandoffWaitIsReplaced' -count=1
    go/scripts/go-dev vet ./internal/daemon ./internal/sessionruntime


## Validation and Acceptance

Each package must report ok. Exercise a stalled writer with isolated data. A forced exit must identify the active wait and a normal shutdown must preserve the ordering of accepted writes. No test may start a production daemon.


## Idempotence and Recovery

Repeat tests with fresh temporary data. No store format changes are needed. Abandoned observations resume from durable worker history on reconnect.


## Artifacts and Notes

The December 18 incident log showed these events, in UTC.

    14:54:34.309 daemon shutdown began
    14:54:38.358 join mailbox outbox service finished
    14:54:42.897 apply_projection_page finished


## Interfaces and Dependencies

Use core.RecoveryGate for session work, the existing supervisor ownership methods, and atomic publication of the epilogue's current step. Keep the existing database writer and ten-second watchdog.


Initial revision records the incident and the intended shutdown ordering.

December 18 revision records the durable replay boundary and the forced exit test results.

December 18 review revision records the two late work paths and the CLI handoff checks.
