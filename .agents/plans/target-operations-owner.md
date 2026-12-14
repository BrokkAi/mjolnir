# Give target file and process steps one owner, so Windows sessions and their sub-agents share it

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It implements GitHub issue #2051 and the owner decisions of 2026-12-11 and 2026-12-12 described in the Decision Log.


## Purpose / Big Picture

Mjolnir runs coding agents in sessions. A session's agent can start sub-agents, called children, which are sessions with small variations: they share their parent's machine and checkout, and they leave a written report for the parent. On Linux and macOS all of this works. On a Windows computer reached over SSH (an SSH machine with `os = "windows"`), or on local Windows, the parent can use Mjolnir's tools, but it cannot create a child that writes a report, and a parked child cannot be woken: the daemon refuses with "Creating Windows sub-agents with report folders and waking parked Windows sub-agents are temporarily unavailable." The refusal exists because the steps that remove a child's reports and a parked child's wake notice still run POSIX shell scripts, and because a parent that has been busy since a daemon upgrade may not have the daemon's helper build on its computer.

After Milestone 1 of this plan, a Windows session under Mjolnir delegation can start a child; the child hands back and leaves a report; the parent reads that report; the finished child is parked and can be woken again with a message; the child closes; and the parent can later be destroyed, exactly as on Linux. A parent that has been busy since before a daemon upgrade can also start a child. The code that does this does not carry a POSIX script with a Windows branch at each place it touches the target: there is one owner for steps such as "create a private folder", "remove a child's reports" and "remove a file in a stopped worker's root", with one POSIX and one Windows way of doing each, and both sessions and children use it. Later milestones move more steps behind that owner and delete the Windows-only preparation that lifecycle operations do today.

Suspend, resume, checkpoint and Move stay refused on Windows during this plan. They belong to Milestone 3 of `.agents/plans/windows-worker-suspend-resume-move.md`, which the owner scheduled after this plan's Milestone 1.

To see it working, run the live scenario in `Validation and Acceptance` in an isolated Mjolnir instance against the Windows test computer: the parent's conversation shows the child's report text, the parked child answers a second message, the child closes, and `mj --instance <name> destroy <parent>` succeeds and leaves nothing of either session on the Windows computer.


## Progress

- [x] (2026-12-11) Plan written after the owner chose to land the Windows suspend/resume and tools changes first and then build this owner.
- [x] (2026-12-12) Prerequisites on `master`, confirmed at `7c8d9ef7e`: the Windows tools work (#1798) landed its report-folder creation and report reads (`d0a890a4a`), Windows file transfers (`d515b5c82`, `4e9a63b6d`), Mjolnir tools and mailboxes for Windows sessions (`7873e6bbc`), wake-time memory preparation before the session permit (`17e870aa3`), the review gate (`90974be5e`), and the #2051 refusal (`55256c2ef`). The Windows suspend/resume plan (#1795) landed its Milestone 2 cleanup and per-operation preparation (`c1a711e84`, `755ad0276`, `dc46cdd90`, `d658d5aaa`, `7180ed619`). Its Milestone 3 (suspend and resume) has not landed and is now scheduled after this plan's Milestone 1.
- [x] (2026-12-12) Plan revised for the owner's new order (launch fence #1981, then this Milestone 1, then Windows suspend/resume) and for drift found by a read-only map of `master` (report: `.mj/agents/2d164bf2403e48cc2b57d9de4677de28/recon.md` in the planning session's clone, not checked in).
- [x] (2026-12-12) Plan reviewed by the oracle (report: `.mj/agents/e0380c68280085514dfe01bbce558607` in the planning session's clone). Its findings are folded in: wake and direct child close also need preparation, spawn preparation must fail visibly, and the fence gates only the lifting of the refusal.
- [x] (2026-12-13) Milestone 1a, steps 1–3: `targets.Operations` with report-folder creation and parked-notice removal (a591bd7b9), and report removal bound to open folders on Windows (55d3df742). Behind the #2051 refusal.
- [x] (2026-12-14) Milestone 1a, step 4: preparation before admission for child start, wake and direct close through one shared function (`prepareWindowsBeforeAdmission`), the wake's notice removal, and one decision point for a wake's upgrade refusal. Landed with Milestone 1b in e940609d2.
- [x] (2026-12-13) Prerequisite for Milestone 1b: the launch fence (#1981) landed in 09564fc26. Milestone 1a starts after it, not alongside it as the owner had approved; the approval was missed while the fence was in review.
- [x] (2026-12-13) Prerequisite for Milestone 1b, replaced by the owner: Windows orphan destroy cannot act today, because orphan discovery sends a generic `find` command that Mjolnir refuses for a Windows SSH target, so no Windows orphan is ever found (#2122). Preparing the helper for orphan destroy moves into #2122, together with Windows discovery, scoped to the orphan actually found. CLI destroy, startup cleanup, create rollback and (with step 4) child close prepare before admission; phone/web destroy does not, by the owner's 2026-12-11 decision.
- [x] (2026-12-14) Milestone 1b: #2051 refusal lifted and the Windows session notice updated (e940609d2). Live acceptance passed on the Windows test computer at 66374023c: report through `read_remote`, park without a stale notice, wake, sibling reports kept, close and destroy leaving nothing behind, spawn across a daemon restart, wake and close across a restart with project memory off. Follow-ups found there: #2123, #2124.
- [x] (2026-12-14) #2122: Windows bare-SSH orphan discovery and ownership reads run through the pinned helper; orphan destroy discovers the reported orphan, prepares its host outside admission, and rechecks the lifecycle once admitted.
- [ ] Milestone 2: private file writes and profile clearing through the owner; per-call-site Windows branches added by #1798 removed.
- [ ] Milestone 3 (of this plan): owned-folder cleanup, launch-record removal and rollback through the owner; per-operation Windows helper preparation in create, Retry Launch, interrupted-create replay and Destroy reduced to calls of the one preparation function; the prepared-target overlay that existed only for it removed.


## Surprises & Discoveries

- Observation: about 95 places build a `sh -c` command for a target in 30 production files under `go/internal/controller`, `go/internal/targets` and `go/internal/workerstaging`. That is a textual count and includes unrelated commands; the steps a child's life needs are far fewer.
  Evidence: a read-only map made while planning, summarised in `Context and Orientation`.

- Observation: a child's report folder is created before the child exists, while `StartSubagentSession` holds upgrade admission (the "subagent admission" activity) and before the child is registered. The child's own provisioning therefore cannot supply the Windows helper for that step, and preparation must happen before that admission is taken, not merely before registration.
  Evidence: `go/internal/daemon/daemon_create.go`, `StartSubagentSession` takes `core.UpgradeActivity("subagent admission")` and later calls `PrepareSubagentReportRoot` inside the registration closure.

- Observation: the one preparation function this plan asked for already exists. `workerstaging.PrepareWindowsCleanupWorker(executor, locator)` publishes the daemon's pinned build to a Windows computer's store, and `prepareWindowsCleanupHosts` in `go/internal/daemon/windows_cleanup_prepare.go` calls it for a list of computers outside admission, with cancellation. Create, Retry Launch, interrupted-create replay and Destroy all reach it.
  Evidence: `go/internal/daemon/windows_cleanup_prepare.go` (`prepareWindowsCleanupHosts`, `prepareWindowsCleanupHostsUsing`).

- Observation: parking is not suspending. A finished child is parked by stopping its worker; waking it restarts the worker with `StartWorkerDurably` from `UnparkSubagentWorker`. Neither needs checkpoint, suspend or resume. Only the daemon's automatic suspend of a parked child that owns an environment after 24 idle hours (`go/internal/daemon/daemon_idle_parked_suspend.go`, commit `94c25e391`) needs suspend, and it already skips Windows. Ordinary borrowed children own no environment, so that suspend never applies to them.
  Evidence: `go/internal/controller/controller_subagent_park.go` (`stopIdleSubagentWorker`, `UnparkSubagentWorker`), `daemon_idle_parked_suspend.go` (the Windows skip).

- Observation: waking a parked child can upload under its session permit. `UnparkSubagentWorker` enters `store.RunAdmitted` and then calls `workerstaging.RefreshInstalledWorkerBinary`, which reaches `InstallWorkerBinary` when the child's installed build is older than the daemon's. The preparation that runs before the permit covers only SSH project memory. Direct child close is a second entry: `CloseSubagentRequest` (`daemon_close.go`) takes admission without preparation, and `stopBorrower`'s SSH cleanup needs the pinned helper.
  Evidence: `controller_subagent_park.go` (`UnparkSubagentWorker`), `daemon_close.go` (`CloseSubagentRequest`), `controller_lifecycle.go` (`teardownStoppingSession`), `targets_cleanup.go` (local Windows cleans in process). Found by the oracle's review.

- Observation: the Windows session notice still tells the user that starting report-bearing sub-agents and waking parked ones is unavailable.
  Evidence: `directCheckoutNotice` in `go/internal/controller/controller_worktree.go` and its test.

- Observation: `removeDaemonReturnNotice` in `controller_subagent_park.go` runs `sh -c 'rm -f -- …'` and logs a failure only at DEBUG. On Windows it fails every time and leaves the notice in place, so a woken Windows child could receive a stale "daemon returned" wake.
  Evidence: the function body on `master` at `7c8d9ef7e`.

- Observation: report reclamation interprets report paths with the daemon's own path rules (`core.HostPathFileName`, `core.HostPathParent`, `core.PathComponents` in `cleanupOwnedReports` and `validateReportRoot`), not the target's. On a Linux daemon a Windows report path such as `C:\work\repo\.mj\agents\<id>` would be split wrongly.
  Evidence: `go/internal/controller/controller_subagents.go`; the caller is `controller_environment.go` (reclamation), not `review_host_controller_environment.go` as the first version said.


## Decision Log

- Decision: build one owner for target file and process steps, used by sessions and children, instead of adding a Windows branch at each call site.
  Rationale: the owner said, on two review check-ins, "this sure sounds like we don't have the right abstraction yet" and "children are just sessions with minor variations, so again, this sounds like we don't have the right abstraction in place". Review rounds on #1795 and #1798 kept finding one more call site that assumed POSIX. One owner makes Windows support a matter of implementing each step once.
  Date/Author: 2026-12-11, owner and parent.

- Decision: land the reviewed Windows suspend/resume and tools changes first, keeping their per-operation helper preparation and the #2051 refusal, and do this plan afterwards.
  Rationale: owner's choice (`land_slices_then_owner`). Both changes were tested; delaying them would make them harder to merge. Master carries the per-operation preparation until Milestone 3 removes it.
  Date/Author: 2026-12-11, owner.

- Decision: the order of the remaining Windows work is the launch fence (#1981), then this plan's Milestone 1 (Windows sub-agents), then Milestone 3 of the Windows suspend/resume plan (suspend and in-place resume).
  Rationale: owner's choice on 2026-12-12 ("fence, then sub-agents, then M3"). Consequences for this plan: children must work on Windows without suspend or resume; the automatic suspend of idle parked children keeps skipping Windows until both suspend and resume work there (the #1795 note on `daemon_idle_parked_suspend.go`); and Milestone 1 builds on the fence, so a child's launch and wake decide from records tied to that launch.
  Date/Author: 2026-12-12, owner.

- Decision: extend the existing worker-control code in `go/internal/targets` instead of adding a package.
  Rationale: `targets.WorkerControlPlan` already carries a target and a sequence of steps, and `targets.ControlWorkerStager` already lets `targets` call back into `workerstaging` without a dependency cycle. `AGENTS.md` forbids new packages created only to reorganize code.
  Date/Author: 2026-12-11, parent, on advice of the review advisor.

- Decision: each operation keeps the guarantees its call site enforces today; there is no generic "remove tree".
  Rationale: removing a child's reports checks the child IDs, refuses a report root that is a symbolic link, and keeps sibling children's reports in a shared folder. A generic removal cannot express that, and losing it would delete the wrong files.
  Date/Author: 2026-12-11, parent, on advice of the review advisor.

- Decision: operations never upload anything. On Windows they run a Mjolnir binary already on the computer: the worker root's own installed `hel.exe` when the step concerns that root and it is installed, otherwise the daemon's pinned build already published in the computer's worker store, run read-only. Preparation publishes the pinned build, and lifecycle code calls it before taking admission for any step that needs it.
  Rationale: Mjolnir runs no PowerShell on Windows targets (owner rule, 2026-12-10), so target steps there are `hel.exe` subcommands, which need the binary on the computer. An upload must not happen while admission or a session permit is held (`AGENTS.md`, control plane and data plane).
  Date/Author: 2026-12-11, parent.

- Decision: helper preparation reuses the existing publisher, `workerstaging.PrepareWindowsCleanupWorker`; no second upload path is added. A child's start calls it through the strict single-host form that `prepareWindowsCreateHosts` already uses (which returns the error), not through `prepareWindowsCleanupHostsUsing` (which logs and continues). It runs before `StartSubagentSession` takes upgrade admission, only when a report step will run on a Windows SSH computer; a replayed completed request and a report-free reviewer start do not prepare. For an independently placed orchestrator, the computer prepared is its chosen destination, and the admitted placement is checked against the prepared one.
  Rationale: one mechanism per job (`AGENTS.md`). Destroy treats a preparation failure as a warning because the target-loss policy decides what an unreachable computer means there; a child's start has no such policy, and without the helper the report step would fail later with the less useful "published Windows worker unavailable". The pinned digest is fixed for one daemon and platform (`worker_binary_process.go`, the pinned runner), so a digest cannot change between preparation and use within one daemon.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: waking a parked Windows child prepares its new worker build before the session permit with the existing recovery preparation (`workerstaging.PrepareRecoveryWorkerBinary`), and only promotes the prepared candidate under the permit; direct child close prepares the pinned helper before `CloseSubagentRequest` takes admission. A failed wake reads the exit record through the pinned helper, so wake preparation also publishes it.
  Rationale: no upload under admission or a session permit (`AGENTS.md`). Both paths were missing from the first version.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: after the launch fence, a wake prepares the current worker build and the pinned helper before `store.RunAdmitted`, as before, and under the permit settles an earlier dead launch through the same code recovery uses (`FenceDeadWorker`, then `FenceDeadWorkerWithPrepared` with the prepared candidate's executable when it returns `launchfence.WorkerInstallRequired`), and only then promotes the prepared candidate. Nothing uploads under the permit. When nothing was prepared (the installed build is current) and settlement still reports `WorkerInstallRequired`, the wake reports that error; it does not repair a hand-deleted or replaced installed worker.
  Rationale: the fence made settlement under the permit run before the install, and settlement itself can need the newer build when the installed one cannot read the fence. Reusing recovery's settlement keeps one path for that, and the report-not-repair rule is the owner's `scope_out_deletion` decision for the fence.
  Date/Author: 2026-12-13, parent, from the step-4 implementer's map of `master` after 09564fc26.

- Decision: the wake's preparation runs in `UnparkSubagent` before `runLifecycle`, because `lifecycleTask.execute` (`daemon_lifecycle.go`) takes the worker permit before it calls `UnparkSubagentWorker`. The prepared candidate and its target are passed into the callback, which checks the placement is unchanged, settles through recovery's code, and promotes without uploading. In Milestone 1a this applies to Windows SSH targets only (local Windows never uploads, and POSIX behaviour stays unchanged); a Windows SSH wake that arrives without a prepared candidate is an error, not an upload. A parked child's Move calls `UnparkSubagentWorker` inside its own lifecycle without a candidate and keeps today's behaviour, which is safe because Move refuses Windows sources and destinations before it starts (#1795). Moving POSIX wake preparation out of the permit too belongs with Milestone 3's single preparation function.
  Rationale: preparing at the top of `UnparkSubagentWorker` would still upload under the already-held permit; found by the step-4 implementer.
  Date/Author: 2026-12-13, parent.

- Decision: the wake, not the park, removes a parked child's daemon-return notice. Under the wake's permit, after settling the earlier launch and before starting the worker, the wake removes the notice through `Operations.RemoveWorkerRootFile` and fails if it cannot (a missing file is success); park's best-effort removal is deleted.
  Rationale: a parked child has no running worker, so nothing writes a new notice while it is parked, and any notice present at wake is stale. Park cannot always remove it on a Windows computer: across a daemon upgrade the new daemon's pinned helper may not be published there yet, and park only logs a WARN. The wake already prepares the helper before its permit, so removing it there holds for every way park can miss it (an upgrade, an unreachable computer, a crash between stop and removal). Review finding on Milestone 1a's first commit.
  Date/Author: 2026-12-13, parent.

- Decision: step 4 (preparation before admission) lands together with Milestone 1b, not behind the refusal. After steps 1–3 land, the step-4 branch merges `master`, adds the wake's notice removal, removes the refusal (step 5), and tests start, wake and close ordering through the production entry points (`StartSubagentSession`, `UnparkSubagent`, `CloseSubagentRequest`); the live acceptance (step 6) runs before that push. No test-only path around the refusal.
  Rationale: the refusal runs first in both entry points, so behind it no test can drive a real Windows start or wake through preparation, settlement, promotion and start; a test-only bypass would be a second way in. Landing step 4 behind the refusal was only needed while the launch fence was in review, and the fence has landed.
  Date/Author: 2026-12-13, parent.

- Decision: Milestone 1b waits for #2117. Report removal on remote Windows runs through the daemon's pinned helper read-only, and two destroy paths reach it without preparing that helper first: phone/web destroy (accepted under its destroy hold; its comment says a missing helper is prepared after the hold, but nothing does) and orphan destroy. Neither is reachable for reports before the refusal is lifted, and both gaps affect every helper-dependent Windows cleanup step, so they are fixed on their own rather than inside step 1–3's commits.
  Rationale: review finding on Milestone 1a's report removal; map of reclamation paths by the implementer (`report-reclamation-paths.md` in its report directory, not checked in).
  Date/Author: 2026-12-13, parent.

- Decision: Windows report removal opens the project or workspace once as an `os.Root`, walks `.mj` then `agents` (or `.mj-agents`) through the open handles, checks each step through its parent handle against the folder actually opened (`os.SameFile`), and deletes only through those handles. Steps 1 and 3 (report-folder creation and notice removal) are pushed first, on their own, so the wake's notice removal can build on them. The POSIX script keeps its window between its symlink checks and its `cd` until #2119.
  Rationale: owner decision at Milestone 1a's review check-in (round 3). A check by path followed by an open by path let a swap redirect an irreversible delete, and an agent whose harness may only write in its workspace could use that to cause a delete outside it, because the helper runs with the account's full rights. The walk uses only the Go standard library.
  Date/Author: 2026-12-13, owner.

- Decision: for #2117, phone/web destroy stays as on master: accepted immediately under its destroy hold, it does not prepare the Windows cleanup helper, and its Windows cleanup is best effort per step, so after an upgrade it can leave a Windows child's report or worker folder on that computer. Only orphan destroy changes: it checks the user's confirmation before contacting a computer, prepares the helper before its admission, and repeats the lifecycle check once admitted. A cancelled preparation now ends its upload before returning, on every path that prepares.
  Rationale: the owner's decision of 2026-12-11 (`windows-worker-suspend-resume-move.md`, round-6 check-in: "phone Destroy keeps immediate acceptance and never prepares a worker") and round 13 (best-effort Force Destroy) already settled phone destroy; a stale code comment made it look like a gap. Three review rounds of a prepare-before-acceptance design drew findings only from going against that decision. Owner decision at #2117's review check-in.
  Date/Author: 2026-12-13, owner.

- Decision: the wake prepares inside the joinable unpark lifecycle task, after `BeginResumableWork` releases its short registration hold and before `EnterForeground` and the worker permit, instead of in `UnparkSubagent` before the lifecycle starts. Only a remote Windows SSH child prepares there, as background preparation work that a handoff cancels; the task owns the prepared candidate and closes it on every exit. Preparation stays ahead of the first mutation everywhere; operations do not catch a missing helper and retry.
  Rationale: preparing before the lifecycle made a second wake meet the preparation gate and be refused instead of joining, on every platform, and needed extra code to hand the candidate across. Inside the task, concurrent wakes join through the existing lifecycle join and the hand-over code goes away. Catch-and-retry was considered and rejected: a missing helper proves only that one command did not start, not that the enclosing lifecycle has no earlier effects, and an accepted phone destroy cannot release its admission to prepare (oracles, 2026-12-13). This supersedes "the wake's preparation runs in `UnparkSubagent` before `runLifecycle`" below.
  Date/Author: 2026-12-13, parent, on advice of the oracle.

- Decision: #2117 ships only the general preparation fixes (a cancelled preparation ends its upload, downloads and the download path's cache-lock wait are cancellable, expected cancellation is not logged as a warning) and a check that a cancelled recovery request starts no deletion. Windows orphan-destroy preparation is dropped from it and moves into #2122, which must first make orphan discovery work on Windows and then prepare only the hosts of the orphan it found. The Milestone 1b condition on orphan destroy is replaced accordingly.
  Rationale: owner decision at #2117's round-3 check-in. No Windows orphan can be found today (#2122), so the preparation guarded nothing but contacted every host the session had touched before the scan came back empty; review rounds kept finding problems only in that part.
  Date/Author: 2026-12-13, owner.

- Decision: an upgrade-handoff refusal during a wake is decided in one place, where the unpark lifecycle's result comes back: it counts as yielded (no failure notice or failure log; waiters still get the refusal). It relies on the wake never asking the upgrade gate for admission after it launches the worker, which a comment at the check records. A parked Move is excluded, because it can be refused after starting a worker. Wake preparation returns the gate's own refusal, as start and close do, instead of a separate sentence.
  Rationale: owner decision at Part B's review check-in #3. Rounds 7–9 each found one more stage of the wake missing the rule; one decision point covers every stage and removes the extra wording.
  Date/Author: 2026-12-14, owner.

- Decision: preparation's cancellation is prompt for the network download, the cache-lock wait and the SSH upload, but a cancel may wait for one in-progress local read of the worker executable (or another launch's first read of it): the shared, memoized worker-file check (`VerifyWorkerBuild`) stays as on master, keeping one read for concurrent launches and its check that the file did not change during the read. A successful cache link is a commit point whose directory sync always finishes.
  Rationale: owner decision at #2117's review check-in. Making local hashing cancellable had bypassed the shared check at seven places, a regression for every launch; preparation holds no upgrade admission, so a local read does not delay a daemon handoff.
  Date/Author: 2026-12-14, owner.

- Decision: the launch fence (#1981) gates only the lifting of the #2051 refusal (Milestone 1b), not the owner work (Milestone 1a).
  Rationale: a failed wake uses the exit record to mark a child Error or return it to Parked (`controller_subagent_park.go`, the failed-wake handling after `StartWorkerDurably`), so that evidence must belong to this launch before Windows wakes are allowed. The report and cleanup steps do not read launch evidence and can be built and reviewed behind the refusal while the fence is in progress. This keeps the owner's order for what users see.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: move one operation at a time through both platforms, starting with sub-agent reports, rather than moving every POSIX step first.
  Rationale: a POSIX-only first pass changes nothing anyone can observe and risks regressions; reports are what blocks Windows children (#2051), so they give the first visible result.
  Date/Author: 2026-12-11, parent, on advice of the review advisor.

- Decision: Windows follows the policy Linux already has wherever one exists (for example, Destroy treats each cleanup step as best effort, cancellation stops it, stopping a sub-agent is strict).
  Rationale: owner decision of 2026-12-11 on #1795 (`inherit_linux_policy`). Windows differences belong in how a step runs, not in what the lifecycle decides.
  Date/Author: 2026-12-11, owner.

- Decision: an orchestrator placed on a Windows target of its own (not borrowing its parent's checkout) stays refused by the existing Windows rule that a bare Windows target runs only in a selected checkout and has no managed clone (`controller/controller.go`). Lifting the #2051 refusal does not change that rule.
  Rationale: the rule belongs to Windows targets in general, not to children; changing it is separate work.
  Date/Author: 2026-12-12, parent.


## Outcomes & Retrospective

None yet.


## Context and Orientation

Mjolnir is a Go program under `go/`. Its daemon (`mj daemon-run`, code in `go/internal/daemon` over `go/internal/controller`) owns the session records and runs lifecycle operations: create, Destroy, suspend, resume, Move. Each session has a worker, the program `hel` (`hel.exe` on Windows, built from `go/cmd/mj-worker`), which runs the agent on the session's target. A target is the machine a session runs on; a placement is the recorded target of one session. The worker root is the folder on the target that holds one worker's files, including its installed copy of the worker program.

Two kinds of permission matter here. Admission (upgrade admission, taken with `core.UpgradeActivity`) is the daemon's decision that a daemon-owned operation may run now; while it is held, a daemon upgrade waits for it, so work under it must take seconds, not minutes. A session permit serialises operations on one session. Neither may be held across a large upload.

On Windows, Mjolnir runs no PowerShell. Every step on a Windows target is a subcommand of the worker program, run directly with an argument list. The subcommands are declared in `go/internal/workerbin/cli.go` (for example `ensure-directory`, `windows-cleanup` and `remove-raw-launch-record`). Each Windows computer keeps a content-addressed worker store under the account's home (`.local\share\hel\worker-binaries\<sha256>\hel.exe`); the daemon's pinned build is the build the daemon chose at startup, identified by its SHA-256 digest. The read-only pinned runner (`NewPinnedWindowsStoreRunnerReadOnly` in `go/internal/workerstaging/worker_binary_process.go`) runs that pinned build from the store without uploading, and fails with "published Windows worker unavailable" when it is absent. `workerstaging.PrepareWindowsCleanupWorker` publishes it.

The code that already acts as an owner for some target steps is in `go/internal/targets`. `targets.WorkerControlPlan` (`targets_worker_daemon.go`) describes a sequence of control steps for one target and runs them with `Execute(executor, stager)`. `targets.ControlWorkerStager` (same file) is an interface `targets` uses to ask `workerstaging` to stage a control worker or run a Windows store operation, which keeps the import direction from `workerstaging` to `targets`. `targets.WindowsTarget.WorkerCommand` (`targets_windows_target.go`) builds a direct Windows command line for a worker subcommand over SSH or locally; `ControlCommand` in the same file is reserved for the frozen stop, holder and liveness controls and must not grow. `targets_cleanup.go` holds typed cleanup plans for closing and retiring sessions and children. The function that decides whether a target is Windows over SSH or local Windows is `targets.WindowsTargetOf`. Paths on a target are interpreted with the helpers in `go/internal/core/target_path.go`, never with `path/filepath` or the daemon's host-path helpers.

The steps of a child's life, and where they are on `master` at `7c8d9ef7e` (line numbers drift; search for the names):

Start. `RuntimeState.StartSubagentSession` in `go/internal/daemon/daemon_create.go` serves `spawn_agent`, `ask_oracle` and the direct API; `startOrchestratorSession` in the same file serves `spawn_orchestrator`. An ordinary child borrows its parent's target and checkout (`controller_subagents.go`, the borrowed-child path); it gets no worktree of its own.

Report folder creation. `PrepareSubagentReportRoot` and `prepareReportDir` in `go/internal/controller/controller_subagents.go`. POSIX runs a shell script (`prepareReportDirScript`) that creates the root, adds a Git exclude and prints the physical path; local Windows calls `core.PrepareSubagentReportDirectory` in process; SSH Windows runs `ensure-directory` through the read-only pinned runner. This already works on all three; Milestone 1 moves it behind the owner without changing its behaviour.

Report reads. The parent reads a child's report through the daemon's file API in `go/internal/daemon/server_runtime_api.go` (`fetchArguments`, `readLinesArguments`, `fetchTargetPath`, `workerCommandSpecFor`), which are Windows-aware since #1798.

Parking. `stopIdleSubagentWorker` in `controller_subagent_park.go` stops a finished child's worker, then `removeDaemonReturnNotice` deletes the worker root's daemon-return notice (`core.DaemonReturnNoticeFile`) with `sh -c rm`. That removal is POSIX-only.

Wake. `UnparkSubagentWorker` in `controller_subagent_park.go` restarts a parked child's worker with `StartWorkerDurably`. Before its permit it prepares SSH project memory; under the permit it calls `workerstaging.RefreshInstalledWorkerBinary`, which uploads when the installed build is old. Its failure handling reads the worker's liveness and exit record; the launch fence (#1981) ties those to the launch.

Close. `CloseSubagentRequest` in `go/internal/daemon/daemon_close.go` takes admission and reaches `teardownStoppingSession` and `stopBorrower` (`controller_lifecycle.go`). A borrowed child's SSH Windows cleanup runs the pinned helper; local Windows cleans in process (`targets_cleanup.go`).

Report reclamation. When an environment is destroyed, reclamation in `go/internal/controller/controller_environment.go` reads the environment's report rows and calls `cleanupOwnedReports`, which builds a `subagentReportCleanup` and runs `removeReportDirsScript` with `sh -c`. It validates the root (`validateReportRoot`: the root ends in a report-root suffix and has no `.` or `..` components), checks that child IDs are hexadecimal, refuses a symbolic-link root, and keeps sibling children's reports. It has no Windows path and reads paths with the daemon's rules.

The refusal. `core.RequireChildReportTarget` in `go/internal/core/windows_child_gate.go` returns the refusal for a Windows placement. It is called from `controller_subagents.go` (report-root preparation, recovery, and wake) and from `daemon_create.go` (child start, recovery, parked wake, and a `spawn_orchestrator` destination). Reviewers and brief writers, which have no report folder, are allowed.

Idle parked suspend. `daemon_idle_parked_suspend.go` suspends a parked child that owns an environment after 24 idle hours, and skips Windows placements. This plan does not change it; the Windows suspend/resume plan lifts the skip only when both suspend and resume work on Windows.

Per-operation preparation. Create, Retry Launch, interrupted-create replay and Destroy each publish the pinned build on Windows computers before admission (`go/internal/daemon/windows_cleanup_prepare.go`; `prepareWindowsCreateHosts`, `prepareWindowsCleanupTree`; callers in `daemon_create.go`, `daemon_resume.go` and `daemon_close.go`). `preparedCreateTarget` in `daemon_create.go` carries the prepared Windows target overlay into registration and provisioning. Milestone 3 of this plan reduces these to calls of the one preparation function.

Steps that remain POSIX-only and are out of scope here, because Windows suspend, Resume and Move are still refused before they run: suspend lifecycle records (`controller_lifecycle_origin_delta.go`), checkpoint and Move transfers (`controller_checkpoint_staging.go`, `sessionruntime/checkpoint_transfer.go`, `controller_move_session_*.go`), snapshot caches (`controller_checkpoint_host_cache.go`), and worktree file operations (`controller_worktree.go`). They should move behind this owner when the Windows suspend/resume plan reaches them.


## Plan of Work

Add one file, `go/internal/targets/target_operations.go`, defining `targets.Operations`, built for one target from its locator and a `ControlWorkerStager`. Its methods are the steps callers need, each named for its job and keeping its guarantees. For a POSIX target a method builds exactly the command the current call site builds today (move the script, do not rewrite it). For an SSH Windows target it runs a worker subcommand with `WindowsTarget.WorkerCommand`: through the worker root's installed `hel.exe` when the step concerns that root and the root is installed, otherwise through the read-only pinned runner via the stager. For local Windows it calls the same Go function the subcommand uses, in process. A method never uploads; when no usable binary is on the computer it returns `targets.ErrWindowsHelperUnavailable`, wrapped with the target and the step, so callers and users see what is missing. Path arguments are interpreted with the target's path rules (`core/target_path.go`).

Milestone 1a moves the child steps behind the existing refusal, in this order, with tests passing after each step. None of it changes what a user sees.

1. Add `Operations.EnsurePrivateDirectory` and move `prepareReportDir`'s three branches into it unchanged, keeping the optional Git exclude and the check that the locator names the expected session. `PrepareSubagentReportRoot` calls the owner.

2. Add `Operations.RemoveSubagentReports(executor, reportRoot, childIDs)`. Implement the Windows side once in Go, as a function beside `core.PrepareSubagentReportDirectory`, with the guarantees of `removeReportDirsScript`: validate the root with target path rules, refuse a root that is a symbolic link or other reparse point (a junction), refuse a `.mj` parent that redirects elsewhere, require hexadecimal child IDs, remove only `<root>/<id>` for the given IDs, and leave siblings. Add a `workerbin` subcommand that runs it (declared in `cli.go`), and call the function in process for local Windows. Change `cleanupOwnedReports` and `validateReportRoot` to use target path helpers, and `subagentReportCleanup.execute` to call the owner; the POSIX script moves into the owner unchanged. Parent Destroy already prepares the pinned helper for the environment and its borrowers (`windowsCleanupHosts`), so reclamation uses it read-only.

3. Add `Operations.RemoveWorkerRootFile(executor, workerRoot, name)` for a file directly under a stopped worker's root, and change `removeDaemonReturnNotice` to call it. On SSH Windows use the daemon's pinned helper read-only, because a child's installed `hel.exe` can be older than the subcommand; on local Windows remove the file in process. A missing file is success. Keep the rule that the worker has exited first. Any other failure is one WARN naming the session, because the next wake may then deliver a stale return.

4. Prepare before admission on every child path that runs a Windows step:
   - Start: in `StartSubagentSession` and `startOrchestratorSession`, before `core.UpgradeActivity` is taken, when a report step will run on a Windows SSH computer, publish the pinned helper with the strict single-host call and return its error. Skip it for a replayed completed request and a report-free reviewer. For an orchestrator placed on its own destination, prepare that destination and check the admitted placement matches it.
   - Wake: in `UnparkSubagentWorker`, before `store.RunAdmitted`, prepare the child's worker build with `workerstaging.PrepareRecoveryWorkerBinary` and publish the pinned helper; under the permit only promote the prepared candidate. `RefreshInstalledWorkerBinary` must not upload there.
   - Close: before `CloseSubagentRequest` takes admission, publish the pinned helper for the child's Windows SSH computer, following Destroy's best-effort policy for an unreachable computer.

Milestone 1b, after the launch fence (#1981) has landed:

5. Remove `core.RequireChildReportTarget` and every call site, and the tests that assert the refusal, keeping one test that shows POSIX behaviour unchanged. Update the Windows session notice in `directCheckoutNotice` (`controller_worktree.go`) and its test so it no longer says starting and waking sub-agents is unavailable, and translate the changed text into every catalog. Keep the Windows skip in `daemon_idle_parked_suspend.go` and the existing refusals for Windows suspend, resume, Move and own-placement Windows orchestrators.

6. Run the live acceptance below.

Milestone 2 moves private file writes and profile clearing. Add `Operations.WritePrivateFile` and `Operations.ClearProfile`, and move to them the call sites in `go/internal/workerstaging/worker_binary_install.go` (`ClearProfileConfiguration`, the candidate manifest in `InstallReloadCandidate`), the memory seed staging in `worker_binary_launch.go`, and the launch configuration writes in `worker_binary_upgrade.go`, deleting the per-call-site Windows branches #1798 added. Keep the memory seed's own lock and ordering; the owner only runs the steps.

Milestone 3 of this plan moves owned-folder cleanup, launch-record removal and rollback onto the owner, through the typed plans in `targets_cleanup.go` (which already sequence stop-before-delete), and reduces the per-operation preparation in create, Retry Launch, interrupted-create replay and Destroy to calls of the one preparation function at one place per operation. Then delete the parts of `preparedCreateTarget` in `daemon_create.go` that existed only to carry that preparation into registration and provisioning, keeping its behaviour where a test still needs it. Before deleting anything, check the case the review advisor named: a create that fails after reserving a placement and before installing the worker, on a Windows computer whose store does not have the pinned build yet, must still clean up; with the preparation function called before admission, the binary is on the computer when rollback runs.


## Concrete Steps

Work in a worktree of this repository at `origin/master`. Milestone 1a can start at once; Milestone 1b starts after the launch fence has landed. Build and test with the project's helpers from `go/`:

    cd go
    ./scripts/go-dev build ./...
    ./scripts/go-dev test ./internal/targets ./internal/controller ./internal/daemon ./internal/workerbin ./internal/core -run 'Subagent|Report|Operations|Park|Notice' -count=1
    ./scripts/go-dev vet ./internal/targets ./internal/controller ./internal/daemon
    GOOS=windows ./scripts/go-dev vet ./internal/targets ./internal/controller ./internal/daemon ./internal/workerbin ./internal/workerstaging ./internal/core
    golangci-lint run ./...

Expect every package to report `ok`, and check that each filter ran tests (Go prints `[no tests to run]` and still succeeds when a filter matches nothing). Native Windows tests run on the Windows test computer by cross-compiling test binaries (`GOOS=windows go test -c`) and copying them into a private scratch folder there; the computer has no Go. Do not install anything on its PATH, never touch `%USERPROFILE%\.local\share\hel` by hand, and remove the scratch folder afterwards.


## Validation and Acceptance

Milestone 1b is accepted by a live run in an isolated instance (`env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID mj --instance win-ops ...`) with a bare SSH target for the Windows test computer and `os = "windows"`, using a Windows worker built from the commit under test (`scripts/install.sh` now builds `mj-worker-x86_64-pc-windows-msvc.exe`; for an isolated build, point `MJ_WORKER_DIR` at it). Create a Codex or Claude session there under Mjolnir delegation. Ask it to start a child that writes the line `WIN-OPS-REPORT-<random>` into its report and hands back. The parent's conversation must show the handback and the report line read through `read_remote`. Wait until the child is parked (its worker stopped) and confirm its worker root holds no daemon-return notice. Send the parked child a message asking for a second line `WIN-OPS-WAKE-<random>`; it must wake, write it and hand back. Start a second child, close the first, and confirm the second child's reports are still present. Close the second child, then destroy the parent: the destroy must succeed, and the Windows computer must keep no worker root or report folder for either session. Repeat the child start once with the parent busy since before a daemon restart onto a newer build (stop the daemon, rebuild, start it, and start a child while the parent's turn is still running): the child must start without "published Windows worker unavailable". With project memory turned off, repeat the restart onto a newer build while a child is parked, then wake it and close it directly with `close`: both must succeed without uploading under admission. Stop the instance's daemon and confirm its process exited.

Tests that must exist and pass:
- For each new `Operations` method, a test against a real POSIX target fixture showing it builds the command the old call site built (OpenSSH command building is an integration boundary).
- A native Windows test that runs each new subcommand on a real folder.
- Report removal: symbolic-link (and, on Windows, junction) root refusal and sibling preservation on both platforms, and a Windows report path interpreted correctly on a Linux daemon.
- Preparation: a child start on a Windows parent calls the preparation function before upgrade admission, and report creation under admission never uploads.
- The parked-child notice is removed on Windows after the worker exits, by the pinned helper over SSH and in process locally, and an absent notice is success.
- Wake: waking a parked child whose installed build is older than the daemon's prepares before the permit and never uploads under it.
- A local Windows lifecycle test (start, report, park, wake, close) alongside the SSH acceptance.

Milestone 1a is accepted when these tests pass with the refusal still in place and POSIX behaviour unchanged.

Milestone 2 is accepted when the native Windows tests for profile refresh and candidate staging pass through the owner and `git grep -n 'sh -c'` finds no remaining script in the moved functions. Milestone 3 of this plan is accepted when the cold-store rollback case above passes natively, Destroy of a Windows session follows the best-effort policy, and the preparation-only code is gone from `daemon_create.go` with the create tests still passing.


## Idempotence and Recovery

Each milestone is additive first: add the owner method and its tests, switch callers, then delete the old code, with tests passing after each step, so a partial milestone can stop safely. Every owner step is safe to repeat: creating an existing folder, removing an absent report or notice, and publishing an already published build all succeed. Live tests use an isolated instance; if a test session breaks, destroy it with `mj --instance win-ops destroy <id>`. Never delete files in the Windows worker store by hand. Stop the isolated daemon at the end.


## Artifacts and Notes

The read-only maps made while planning are in the planning session's report directories: `target-ops-map.md` (2026-12-11) and `.mj/agents/2d164bf2403e48cc2b57d9de4677de28/recon.md` (2026-12-12). Their findings that matter here are summarised in `Context and Orientation` and `Surprises & Discoveries`.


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
    func (o Operations) RemoveWorkerRootFile(executor core.CommandExecutor, workerRoot, name string) error

    // Milestone 2
    func (o Operations) WritePrivateFile(executor core.CommandExecutor, root, path string, data []byte) error
    func (o Operations) ClearProfile(executor core.CommandExecutor, spec ProfileClearSpec) error

    var ErrWindowsHelperUnavailable = errors.New("the Mjolnir worker is not on this Windows computer")

`root` is the worker root the step belongs to, or empty when the step does not belong to one (then the pinned store build is used). Add methods only when a milestone moves a caller to them; the signatures above may change to fit the call sites, but each method keeps one job.

Preparation is `workerstaging.PrepareWindowsCleanupWorker(executor, locator)`, called through `prepareWindowsCleanupHosts` in `go/internal/daemon/windows_cleanup_prepare.go`. It may be renamed to say it prepares the helper for any step, not only cleanup; `ControlWorkerStager` gains no upload method.

Milestone 1b depends on the launch fence (#1981): a child's wake must decide from startup and exit records tied to that launch. Milestone 1a does not.


Revision note (2026-12-11): first version, written by the parent after the owner chose to land the Windows suspend/resume and tools changes and then build this owner.

Revision note (2026-12-12): revised after the owner set the order fence, then sub-agents, then Windows suspend/resume. Recorded the landed prerequisites; replaced the proposed new preparation function with the existing `PrepareWindowsCleanupWorker`; moved preparation before upgrade admission in `StartSubagentSession`, where the report folder is actually created; added the parked-child notice removal, the target-path interpretation of report paths, wake, and the idle-parked-suspend skip to Milestone 1; and corrected names that had drifted (`removeDaemonReturnNotice`, `controller_environment.go`, `preparedCreateTarget`). After the oracle's review, split Milestone 1 into 1a (owner steps behind the refusal) and 1b (lift the refusal after the fence), and added preparation for wake and direct close, strict spawn preparation, the notice text, and the old-root-binary, redirecting-parent and local-Windows cases.
