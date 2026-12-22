# Keep upgrade recovery out of the way of opening a chat

Maintain this living ExecPlan according to `.agents/PLANS.md`.

## Purpose / Big Picture

A dashboard opened during an upgrade must be able to attach to a running session while other workers reconnect. The daemon should reclaim obsolete API activity events once and leave already scanned history alone. Measure startup separately because background work overlaps the time spent preparing the first dashboard view.

## Progress

- [x] (2026-12-22 17:09Z) Trace the December 22 handoff and identify the shared transcript queue and repeated cleanup.
- [x] (2026-12-22 17:11Z) Measure the first publication with an isolated large session fixture.
- [x] (2026-12-22 17:13Z) Persist cleanup progress, test restart safety and move cleanup after readiness.
- [x] (2026-12-22 17:18Z) Remove the dependency of opening a session on unrelated transcript reads and verify cancellation and removal.
- [x] (2026-12-22 17:18Z) Validate both changes with focused tests and isolated daemon migration and cleanup tests.
- [x] (2026-12-22 17:20Z) Reproduce and fix a sync reply ending the loading row before transcript delivery.

## Surprises & Discoveries

The 32.6 second handoff included 22.85 seconds waiting for the new daemon. Cleanup ran concurrently with preparation of the first runtime view. It deleted zero events. The selected session's transcript request completed 11.6 seconds after the dashboard timed out, before worker replacement finished.

With 24,000 synthetic sessions and 15 local targets, the first runtime publication took 673 ms and the browser view took 879 ms. This did not reproduce the entire wait. With 24,000 unchanged rows the activity recorder took 827 ms before and 282 ms after preparing a conditional upsert (a statement that inserts or updates only a changed row).

## Decision Log

On December 22, 2026, Codex chose isolated tests and synthetic session records. Starting a second daemon over live records could disturb active workers. Keep the existing attachment timeout, actor ownership and upgrade admission rules.

On December 22, 2026, Codex chose the existing history_meta progress table. The api_activity_after key records the last scanned sequence in the deletion transaction. The api_activity_complete key retires the scan permanently because current releases never add activity events. The daemon waits for startup recovery to finish before admitting cleanup.

On December 22, 2026, Codex chose to publish a connecting view when the daemon installs its actor targets. The dashboard mirrors membership from each snapshot, including its initial snapshot. Its existing chat loading state waits for the transcript. Independent requests reuse the same HTTP client for one snapshot. The feed still checks ordinals and digests and retries an expired cursor.

## Outcomes & Retrospective

Investigation established that the four concurrent readers in the dashboard now use HTTP requests for data the daemon already has in memory. They formerly protected database reads. The focused tests passed with four blocked loads, a fifth completing immediately and cancellation reaching all outstanding loads. The daemon ownership test verifies connecting, ready and removed views. The dashboard test verifies the same handle receives the transcript. The first runtime publication and viewer construction now have separate startup timings in go/internal/daemon/server_runtime_run.go so the next upgrade can distinguish them from concurrent cleanup.

## Context and Orientation

The daemon is the background process that owns SQLite and publishes a view of each session to the dashboard. A relay actor communicates with one session's worker. A tail is the recent transcript at a particular version of that view. The dashboard needs a local handle for a relay actor to open a chat. Historical activity rows in api_events were written by older releases. Current builds keep only the latest activity in api_session_activity.

## Plan of Work

First measure runtimePublication and subscribeBrowserViews in go/internal/daemon/daemon_feed.go with thousands of stopped records and multiple targets. Check the profile for work that scales with the full history.

Next update go/internal/store/database_events.go to commit progress with each batch, and go/internal/daemon/daemon_activity_cleanup.go and daemon_process_run.go to run cleanup once the daemon serves requests. Preserve the SQLite sequence that clients use for replay. Verify with the existing restart and daemon integration tests.

Finally trace the dashboard feed in go/internal/daemon/pollers_runtime_feed.go and pollers_remote.go. Make a session available while unrelated tails are outstanding, retaining the daemon's authority over membership and each tail's version. Exercise the existing remote manager and delayed-load tests.

## Concrete Steps

Run from the checkout root with the repository's normal Go cache. Run tests outside the restricted sandbox.

    go/scripts/go-dev test ./internal/store -run 'TestAPIActivityCleanup' -count=1
    go/scripts/go-dev test ./cmd/mj -run 'TestDaemonCleansLegacyActivityHistory' -count=1
    go/scripts/go-dev test ./internal/daemon -run 'RuntimeFeed|SessionLoad|RemoteHandle|RelayActor|SessionTail' -count=1
    go/scripts/go-dev vet ./internal/store ./internal/daemon
    cd go && golangci-lint run ./...

## Validation and Acceptance

Expect each package to report ok. Restarting the cleanup must skip previously scanned rows, preserve durable messages and never reuse sequence numbers. A blocked transcript must leave another session available. Removing the actor must still remove its handle.

## Idempotence and Recovery

Run only against isolated fixtures. A failed batch rolls back both deletes and progress. A replacement daemon resumes at the first unprocessed row. Repeating the tests needs no cleanup of real user data.

## Artifacts and Notes

December 22 dashboard log timings were 8032 ms waiting for admission and 22850 ms waiting for readiness. The session attachment timed out at 16:58:34 UTC.

## Interfaces and Dependencies

Keep SQLite writes on the existing store writer and session updates on the daemon runtime feed. No new external dependencies, worker commands or wire formats are required.

Revised after review. The dashboard's initial sync can finish before its first transcript. In go/internal/chat/chat_remote.go, only the session view ends loading. Verify with `go/scripts/go-dev test ./internal/chat -run TestATransientErrorBeforeTheFirstSnapshotKeepsTheLoadingRow -count=1`. The old code returned loading=false immediately after a sync failure. The fix passes with both a failure and a successful acknowledgment before the snapshot.
