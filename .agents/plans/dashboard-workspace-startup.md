# Open the terminal dashboard without waiting to save workspace recency

## Purpose / Big Picture

With an existing workspace and running daemon, make the dashboard usable while database writes are backed up. In a real terminal test select an existing workspace, open its manager while a competing write is held and verify the final choice on a subsequent launch.

This living ExecPlan follows `.agents/PLANS.md`. This is plan 1 of 3. Obtain designated review and final user approval before implementation.

## Progress

- [x] (2026-12-18 15:12Z) Correlated the slow request with the writer and traced both workspace saves.
- [x] (2026-12-18 15:31Z) The designated reviewer approved using the exit save alone. Sent plan 1 for final user review.
- [x] (2026-12-18 15:34Z) The user approved the exit-only save.
- [x] (2026-12-18 15:39Z) Reproduced the stall, removed the interactive startup write and verified the next launch in an isolated terminal.

## Surprises & Discoveries

The 09:00 local launch on 2026-12-18 waited 67.383 seconds for the touch request, of which the store job itself took 293 milliseconds. The subsequent dashboard snapshot took 741 milliseconds. A touch writes the current time to last_opened_at and refreshes the published workspace list. It also reports a missing workspace. The dashboard already saves the final active workspace on exit under a shared deadline. The web viewer and new terminals use recency when no workspace is requested. Opening an existing workspace will no longer affect their default until a successful exit save.

## Decision Log

On 2026-12-18 the user approved using the existing exit save as the sole interactive recency update. This avoids introducing a concurrent save that might overwrite a later exit choice. The user accepted the change to what a second client sees before normal exit, after a crash or after an unsuccessful exit save.

## Outcomes & Retrospective

Before the change, the held transaction caused startup to fail with SQLITE_BUSY during touch_workspace. With the change, the workspace manager opened with the transaction still held. After a switch, exit saved the active tab, and reopening without a name left the other timestamp untouched. First creation, explicit workspace changes, daemon recovery and snapshot reads retain their own costs.

## Context and Orientation

In `go/internal/cli/main.go`, startDashboard selects by upgrade handoff, folder binding, explicit name or recency, creating a workspace when necessary. It waits for TouchWorkspace before loading the interactive dashboard. In `go/internal/server/server_api_workspaces.go` that call waits for the daemon's single database writer and a refresh. In `go/internal/cli/dashboard_run.go`, finishDashboard already calls TouchWorkspace for the active workspace after returning the terminal to the user, including during upgrade. The deadline and failure reporting are in `go/internal/cli/dashboard.go`.

## Plan of Work

### Milestone 1. Reproduce startup contention

Extend the isolated real terminal fixture in `go/cmd/mj/termination_pty_test.go`. Use the first launch to create a workspace, quit with the daemon running and create a second workspace in the same instance. Use a deterministic barrier, for example an independent immediate transaction against the fixture's SQLite database in write-ahead log mode. Prove the requested workspace renders and keys open workspace management before releasing the barrier. Confirm the original build stalls. Always release before fixture cleanup.

### Milestone 2. Remove the startup dependency

In startDashboard preserve the selection and creation paths and keep noninteractive behavior. Skip the interactive touch. Remove the second ListWorkspaces request and the workspaces field from loadedDashboard in `go/internal/cli/dashboard.go`. In openDashboardContext, check the selected ID and populate the tabs from the same startup projection. For the legacy default workspace, which disappears from that listing when empty, also accept the existing DefaultWorkspaceExists flag from startup.Runtime.Projection.Metadata. Reuse workspaceExistence from `go/internal/cli/dashboard_drains.go` before adding session-derived workspace IDs. This check detects deletion seen during loading. Later changes remain the responsibility of the existing workspace feed. Preserve unknown-name refusal, load the snapshot and attach as before. Retain the bounded final save and its existing failure report. Update `docs/src/content/docs/cli-reference.md` to describe when a workspace is remembered. Creating a new workspace still timestamps it immediately.

## Concrete Steps

From the repository root run the terminal regression on the original and changed path, then run the affected checks.

    go/scripts/go-dev test ./cmd/mj -run 'Workspace|KeysReachTheDashboard|DashboardDetach|AnOpenTerminalAutomaticallyReexecs'
    go/scripts/go-dev test ./internal/cli ./internal/daemon -run 'Dashboard|Workspace|ShutdownPersistence'
    (cd go && golangci-lint run ./...)

## Validation and Acceptance

The dashboard must respond while the write is held. After releasing it, switch workspaces and quit. Reopening without a name must restore the final workspace. Verify the agreed simultaneous-client behavior, first creation, required rename, explicit unknown name, upgrade selection and deletion. A failed save must remain visible and quit must retain its deadline.

## Idempotence and Recovery

Use disposable daemon data and terminal fixtures. No migration or new durable work is needed. Repeat tests with fresh isolated data.

## Artifacts and Notes

The launch began at 15:00:25.824 UTC. In the daemon log for PID 3417918 the workspace request completed at 15:01:33.925 and the dashboard request at 15:01:34.785. Keep measurements under `$MJ_KEEP_DIR`.

## Interfaces and Dependencies

Keep the HTTP touch endpoint and client signature unchanged. Reuse existing startup and final-save owners, with no new daemon queue or worker protocol.

Revision of 2026-12-18 by the author. After review, clarified the hidden default check and the effect on web clients. Recorded approval and the terminal regression result. Code review identified that a deletion could appear in the startup snapshot after a separate listing. Use only that snapshot to check and display the initial workspace. No change to the workspace store or API.
