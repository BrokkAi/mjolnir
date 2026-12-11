# Give target file and process steps one owner, so Windows sessions and their sub-agents share it

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It implements GitHub issue #2051 and the owner decision of 2026-12-11 described in the Decision Log.


## Purpose / Big Picture

Mjolnir runs coding agents in sessions. A session's agent can start sub-agents, called children, which are sessions with small variations: they share their parent's machine and checkout, and they leave a written report for the parent. On Linux and macOS all of this works. On a Windows computer reached over SSH (an SSH target with `os = "windows"`), the parent can use Mjolnir's tools, but it cannot create a child that writes a report: the daemon refuses with a message that cites #2051, because three steps of a child's life still only work on POSIX systems.

After this plan, a Windows session under Mjolnir delegation can start a child, the child hands back and leaves a report, the parent reads that report, the child closes, and the parent can later be destroyed, exactly as on Linux. A parent that has been busy since before a daemon upgrade can also start a child. The code that does this does not carry a POSIX script with a Windows branch at each place it touches the target: there is one owner for steps such as "create a private folder", "write a private file" and "remove a child's reports", with one POSIX and one Windows way of doing each, and both sessions and children use it. Later milestones move more steps behind that owner and delete the Windows-only preparation that lifecycle operations do today.

To see it working, run the live scenario in `Validation and Acceptance` in an isolated Mjolnir instance against the Windows test computer: the parent's conversation shows the child's report text, the child closes, and `mj --instance <name> destroy <parent>` succeeds and leaves nothing of either session on the Windows computer.


## Progress

- [x] (2026-12-11) Plan written after the owner chose to land the Windows suspend/resume and tools changes first and then build this owner.
- [ ] Prerequisites on `master`: the Windows suspend/resume change (#1795) and the Windows tools change (#1798, with the #2051 refusal) have landed. Record their commits here.
- [ ] Milestone 1: sub-agent report steps through the owner on both platforms; one helper preparation before child registration; #2051 refusal lifted; live acceptance.
- [ ] Milestone 2: private file writes and profile clearing through the owner; per-call-site Windows branches added by #1798 removed.
- [ ] Milestone 3: owned-folder cleanup, launch-record removal and rollback through the owner; per-operation Windows helper preparation in create, Retry Launch, interrupted-create replay and Destroy replaced by the single preparation path; the settings snapshot code that existed only for it removed.


## Surprises & Discoveries

- Observation: about 95 places build a `sh -c` command for a target in 30 production files under `go/internal/controller`, `go/internal/targets` and `go/internal/workerstaging`. That is a textual count and includes unrelated commands; the steps a child's life needs are far fewer.
  Evidence: a read-only map made while planning, summarised in `Context and Orientation`.

- Observation: a child's report folder is created before the child exists, while the parent's registration of the child holds lifecycle admission. The child's own provisioning therefore cannot supply the Windows helper for that step.
  Evidence: `go/internal/daemon/daemon_create.go` (around lines 450-455 and 491-502 when this plan was written): report preparation runs on the parent before `startCreateLifecycle` registers the child.


## Decision Log

- Decision: build one owner for target file and process steps, used by sessions and children, instead of adding a Windows branch at each call site.
  Rationale: the owner said, on two review check-ins, "this sure sounds like we don't have the right abstraction yet" and "children are just sessions with minor variations, so again, this sounds like we don't have the right abstraction in place". Review rounds on #1795 and #1798 kept finding one more call site that assumed POSIX. One owner makes Windows support a matter of implementing each step once.
  Date/Author: 2026-12-11, owner and parent.

- Decision: land the reviewed Windows suspend/resume and tools changes first, keeping their per-operation helper preparation and the #2051 refusal, and do this plan afterwards.
  Rationale: owner's choice (`land_slices_then_owner`). Both changes were tested; delaying them would make them harder to merge. Master carries the per-operation preparation until Milestone 3 removes it.
  Date/Author: 2026-12-11, owner.

- Decision: extend the existing worker-control code in `go/internal/targets` instead of adding a package.
  Rationale: `targets.WorkerControlPlan` already carries a target and a sequence of steps, and `targets.ControlWorkerStager` already lets `targets` call back into `workerstaging` without a dependency cycle. `AGENTS.md` forbids new packages created only to reorganize code.
  Date/Author: 2026-12-11, parent, on advice of the review advisor.

- Decision: each operation keeps the guarantees its call site enforces today; there is no generic "remove tree".
  Rationale: removing a child's reports checks the child IDs, refuses a report root that is a symbolic link, and keeps sibling children's reports in a shared folder. A generic removal cannot express that, and losing it would delete the wrong files.
  Date/Author: 2026-12-11, parent, on advice of the review advisor.

- Decision: operations never upload anything. On Windows they run a Mjolnir binary already on the computer: the worker root's own installed `hel.exe` when the step concerns that root and it is installed, otherwise the daemon's pinned build already published in the computer's worker store, run read-only. One preparation function publishes the pinned build, and lifecycle code calls it before taking admission for any step that needs it.
  Rationale: Mjolnir runs no PowerShell on Windows targets (owner rule, 2026-12-10), so target steps there are `hel.exe` subcommands, which need the binary on the computer. An upload must not happen while admission or a session permit is held (`AGENTS.md`, control plane and data plane). Keeping preparation in one function, called by lifecycle code, ends the pattern where each operation prepared on its own.
  Date/Author: 2026-12-11, parent.

- Decision: move one operation at a time through both platforms, starting with sub-agent reports, rather than moving every POSIX step first.
  Rationale: a POSIX-only first pass changes nothing anyone can observe and risks regressions; reports are what blocks Windows children (#2051), so they give the first visible result.
  Date/Author: 2026-12-11, parent, on advice of the review advisor.

- Decision: Windows follows the policy Linux already has wherever one exists (for example, Destroy treats each cleanup step as best effort, cancellation stops it, stopping a sub-agent is strict).
  Rationale: owner decision of 2026-12-11 on #1795 (`inherit_linux_policy`). Windows differences belong in how a step runs, not in what the lifecycle decides.
  Date/Author: 2026-12-11, owner.


## Outcomes & Retrospective

None yet.


## Context and Orientation

Mjolnir is a Go program under `go/`. Its daemon (`mj daemon-run`, code in `go/internal/daemon` over `go/internal/controller`) owns the session records and runs lifecycle operations: create, Destroy, suspend, resume, Move. Each session has a worker, the program `hel` (`hel.exe` on Windows, built from `go/cmd/mj-worker`), which runs the agent on the session's target. A target is the machine a session runs on; a placement is the recorded target of one session. The worker root is the folder on the target that holds one worker's files, including its installed copy of the worker program.

Two kinds of permission matter here. Lifecycle admission is the daemon's decision that one lifecycle operation may run for a session now; while it is held, a daemon upgrade waits for it, so work under it must take seconds, not minutes. A session permit serialises operations on one session. Neither may be held across a large upload.

On Windows, Mjolnir runs no PowerShell. Every step on a Windows target is a subcommand of the worker program, run directly with an argument list. The subcommands live in `go/internal/workerbin` (for example `ensure-directory`, `write-private-file`, `windows-cleanup` and `remove-raw-launch-record`). Each Windows computer keeps a content-addressed worker store under the account's home (`.local\share\hel\worker-binaries\<sha256>\hel.exe`); the daemon's pinned build is the build the daemon chose at startup, identified by its SHA-256 digest. The read-only pinned runner (extracted during #1798 in `go/internal/workerstaging`) runs that pinned build from the store without uploading, and fails with "published Windows worker unavailable" when it is absent.

The code that already acts as an owner for some target steps is in `go/internal/targets`. `targets.WorkerControlPlan` (`targets_worker_daemon.go`) describes a sequence of control steps for one target and runs them with `Execute(executor, stager)`. `targets.ControlWorkerStager` (same file) is an interface `targets` uses to ask `workerstaging` to stage a control worker or run a Windows store operation (`RunWindowsStoreOperation`), which keeps the import direction from `workerstaging` to `targets`. `targets.WindowsTarget.WorkerCommand` (`targets_windows_target.go`) builds a direct Windows command line for a worker subcommand over SSH or locally; `ControlCommand` in the same file is reserved for the frozen stop, holder and liveness controls and must not grow. `targets_cleanup.go` holds typed cleanup plans for closing and retiring sessions and children, and `targets_windows_local_cleanup.go` stops a local Windows worker before deleting its files. The function that decides whether a target is Windows over SSH or local Windows is `targets.WindowsTargetOf`.

The steps a child's life needs and where they are today (paths on `master` once #1795 and #1798 have landed; line numbers drift, so search for the function names):

The report folder is created by `prepareReportDir` and `PrepareSubagentReportRoot` in `go/internal/controller/controller_subagents.go`. On POSIX it runs a shell script over SSH; #1798 added a Windows branch that runs `ensure-directory` through the read-only pinned runner. The daemon calls it from the create path in `go/internal/daemon/daemon_create.go` before the child is registered.

The report folder is removed by `cleanupOwnedReports` and `subagentReportCleanup.execute` in the same file, during reclamation when an environment is destroyed (`go/internal/controller/review_host_controller_environment.go`). It validates the report root (`validateReportRoot`), checks child IDs and keeps siblings, and runs `sh -c`. It has no Windows path, which is why #2051 refuses Windows children.

The parent reads a child's report through the daemon's file API (`go/internal/daemon/server_runtime_api.go`, the functions that classify the report path and build the worker read command). #1798 made those Windows-aware at their call sites.

The parked-child notice is removed with a POSIX shell command in `go/internal/controller/controller_subagent_park.go` (`removeReturnNotice` or the function near the top of the file that deletes the notice under the worker root).

The #2051 refusal (added by #1798) is one check in the daemon that refuses creating a report-bearing child on a Windows placement (`StartSubagent`, `ask_oracle`, the direct API, and `spawn_orchestrator` to a Windows destination) and refuses waking a parked Windows child. Reviewers and brief writers, which have no report folder, are allowed.

The per-operation Windows preparation that Milestone 3 replaces was added by #1795: before admission, Windows create, Retry Launch, interrupted-create replay and Destroy each publish the pinned build on the Windows computer so their cleanup can run. Search `go/internal/daemon` for `windows_cleanup_prepare` and `prepareWindowsCleanupTree`, and `go/internal/daemon/daemon_create.go` for the prepared configuration (`checkedConfig`) that only exists because of it.

Steps that remain POSIX-only and are out of scope here, because Windows Resume and Move are still refused before they run: suspend lifecycle records (`controller_lifecycle_origin_delta.go`), checkpoint and Move transfers (`controller_checkpoint_staging.go`, `sessionruntime/checkpoint_transfer.go`, `controller_move_session_*.go`), snapshot caches (`controller_checkpoint_host_cache.go`), and worktree file operations (`controller_worktree.go`). They should move behind this owner when the plans that enable Windows Resume and Move reach them.


## Plan of Work

Add one file, `go/internal/targets/target_operations.go`, defining `targets.Operations`, built for one target from its locator and a `ControlWorkerStager`. Its methods are the steps callers need, each named for its job and keeping its guarantees. For a POSIX target a method builds exactly the command the current call site builds today (move the script, do not rewrite it). For a Windows target it runs a worker subcommand with `WindowsTarget.WorkerCommand`, through the worker root's installed `hel.exe` when the step concerns that root and the root is installed, otherwise through the read-only pinned runner via the stager. For local Windows it calls the same Go function the subcommand uses, in process. A method never uploads; when no usable binary is on the computer it returns `targets.ErrWindowsHelperUnavailable`, wrapped with the target and the step, so callers and users see what is missing.

Add one preparation function, `workerstaging.PrepareWindowsHelper(executor, locator)`, which publishes the daemon's pinned build to a Windows computer's store and returns the digest it published. It reuses the existing recovery preparation (`WindowsRecoveryWorkerSource` and `EnsureWindowsRecoverySource` in `go/internal/workerstaging`) rather than adding a second upload path. Lifecycle code calls it outside admission and outside any session permit, before an operation that needs the helper. For POSIX targets it does nothing.

Milestone 1 moves the child report steps. Add `Operations.EnsurePrivateDirectory` (used by report creation) and `Operations.RemoveSubagentReports` (used by reclamation, taking the validated report root and the child IDs, refusing a symbolic-link root and keeping siblings on both platforms). Add a `workerbin` subcommand for removing a child's reports with the same guarantees if no existing subcommand provides them, implemented once in Go and used by local Windows directly. Change `prepareReportDir`, `PrepareSubagentReportRoot` and `cleanupOwnedReports` in `controller_subagents.go`, and the parked-child notice removal in `controller_subagent_park.go`, to call the owner, deleting their own scripts and Windows branches. In `go/internal/daemon/daemon_create.go`, call `PrepareWindowsHelper` for the parent's recorded Windows computer before the child's registration takes admission; a busy parent still running an older worker then has the new pinned build in its store. Finally remove the #2051 refusal and its tests, keeping one test that shows POSIX behaviour unchanged.

Milestone 2 moves private file writes and profile clearing. Add `Operations.WritePrivateFile` and `Operations.ClearProfile`, and move to them the call sites in `go/internal/workerstaging/worker_binary_install.go` (`ClearProfileConfiguration`, the candidate manifest in `InstallReloadCandidate`), the memory seed staging in `worker_binary_launch.go`, and the launch configuration writes in `worker_binary_upgrade.go`, deleting the per-call-site Windows branches #1798 added. Keep the memory seed's own lock and ordering; the owner only runs the steps.

Milestone 3 moves owned-folder cleanup, launch-record removal and rollback onto the owner, through the typed plans in `targets_cleanup.go` (which already sequence stop-before-delete), and replaces the per-operation preparation in create, Retry Launch, interrupted-create replay and Destroy with calls to `PrepareWindowsHelper` at one place per operation. Then delete the prepared-configuration code in `daemon_create.go` that existed only to carry that preparation into registration and provisioning, keeping its behaviour where a test still needs it. Before deleting anything, check the case the review advisor named: a create that fails after reserving a placement and before installing the worker, on a Windows computer whose store does not have the pinned build yet, must still clean up; with the preparation function called before admission, the binary is on the computer when rollback runs.


## Concrete Steps

Work in a worktree of this repository at `origin/master` after the prerequisites have landed. Build and test with the project's helpers from `go/`:

    cd go
    ./scripts/go-dev build ./...
    ./scripts/go-dev test ./internal/targets ./internal/controller ./internal/daemon ./internal/workerbin -run 'Subagent|Report|Operations' -count=1
    ./scripts/go-dev vet ./internal/targets ./internal/controller ./internal/daemon
    GOOS=windows ./scripts/go-dev vet ./internal/targets ./internal/controller ./internal/daemon ./internal/workerbin ./internal/workerstaging
    golangci-lint run ./...

Expect every package to report `ok`, and check that each filter ran tests (Go prints `[no tests to run]` and still succeeds when a filter matches nothing). Native Windows tests run on the Windows test computer by cross-compiling test binaries (`GOOS=windows go test -c`) and copying them over; the computer has no Go. Do not install anything on its PATH and never touch `%USERPROFILE%\.local\share\hel` by hand.


## Validation and Acceptance

Milestone 1 is accepted by a live run in an isolated instance (`env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID mj --instance win-ops ...`) with a bare SSH target for the Windows test computer and `os = "windows"`. Create a Codex or Claude session there under Mjolnir delegation. Ask it to start a child that writes the line `WIN-OPS-REPORT-<random>` into its report and hands back. The parent's conversation must show the handback and the report line read through `read_remote`. Start a second child, close the first, and confirm the second child's reports are still present. Close the second child, then destroy the parent: the destroy must succeed, and the Windows computer must keep no worker root or report folder for either session. Repeat the child start once with the parent busy since before a daemon restart onto a newer build (stop the daemon, rebuild, start it, and start a child while the parent's turn is still running): the child must start without "published Windows worker unavailable". Stop the instance's daemon and confirm its process exited.

Tests that must exist and pass: for each new `Operations` method, a test that runs it against a real POSIX target fixture and checks the command it builds is the one the old call site built (integration with OpenSSH command building), and a native Windows test that runs the subcommand on a real folder; for report removal, the symbolic-link refusal and sibling preservation on both platforms; for preparation, a test that a child start on a Windows parent calls `PrepareWindowsHelper` before admission and that report creation under admission never uploads.

Milestone 2 is accepted when the native Windows tests for profile refresh and candidate staging pass through the owner and `git grep -n 'sh -c'` finds no remaining script in the moved functions. Milestone 3 is accepted when the cold-store rollback case above passes natively, Destroy of a Windows session follows the best-effort policy, and the prepared-configuration code is gone from `daemon_create.go` with the create tests still passing.


## Idempotence and Recovery

Each milestone is additive first: add the owner method and its tests, switch callers, then delete the old code, with tests passing after each step, so a partial milestone can stop safely. Live tests use an isolated instance; if a test session breaks, destroy it with `mj --instance win-ops destroy <id>`. Never delete files in the Windows worker store by hand. Stop the isolated daemon at the end.


## Artifacts and Notes

The read-only map of target steps made while planning is in the parent session's report directory (`target-ops-map.md`). Its findings that matter here are summarised in `Context and Orientation`.


## Interfaces and Dependencies

In `go/internal/targets/target_operations.go`, define:

    // Operations runs file and process steps on one target, the same way for
    // sessions and their children. A POSIX target runs the existing shell
    // commands; a Windows target runs worker subcommands with an argument
    // list, never PowerShell, and never uploads.
    type Operations struct {
        locator *core.TargetsTargetLocator
        stager  ControlWorkerStager
    }

    func OperationsFor(locator *core.TargetsTargetLocator, stager ControlWorkerStager) Operations

    // Milestone 1
    func (o Operations) EnsurePrivateDirectory(executor core.CommandExecutor, root, path string) (resolved string, err error)
    func (o Operations) RemoveSubagentReports(executor core.CommandExecutor, reportRoot string, childIDs []string) error

    // Milestone 2
    func (o Operations) WritePrivateFile(executor core.CommandExecutor, root, path string, data []byte) error
    func (o Operations) ClearProfile(executor core.CommandExecutor, spec ProfileClearSpec) error

    var ErrWindowsHelperUnavailable = errors.New("the Mjolnir worker is not on this Windows computer")

`root` is the worker root the step belongs to, or empty when the step does not belong to one (then the pinned store build is used). Add methods only when a milestone moves a caller to them.

In `go/internal/workerstaging`, define:

    // PrepareWindowsHelper publishes the daemon's pinned worker build to a
    // Windows computer's store. Call it outside admission and outside any
    // session permit. It does nothing for a POSIX target.
    func PrepareWindowsHelper(executor core.CommandExecutor, locator *core.TargetsTargetLocator) (digest string, err error)

It must reuse `WindowsRecoveryWorkerSource` and `EnsureWindowsRecoverySource`; `ControlWorkerStager` gains no upload method.


Revision note (2026-12-11): first version, written by the parent after the owner chose to land the Windows suspend/resume and tools changes and then build this owner.
