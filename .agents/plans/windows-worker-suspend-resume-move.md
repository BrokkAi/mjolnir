# Checkpoint, suspend and resume sessions on Windows workers

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It implements the checkpoint and suspend/resume part of GitHub issue #1795; Move and recovery onto another host follow in a separate plan (see Decision Log).


## Purpose / Big Picture

Mjolnir keeps a live copy (a "checkpoint mirror") of every session's checkout and agent state, so that a session can be suspended and resumed later, moved to another computer, or recovered after its computer is lost. Sessions on a Windows computer reached over SSH (an SSH target with `os = "windows"`) refuse all of this today: `mj suspend`, resume, `mj move` and checkpointing all fail with a "not supported on Windows targets" refusal, so the only way to stop such a session is to destroy it.

After this plan, a Windows session keeps a live checkpoint mirror like any other session, and can be suspended and resumed on the same Windows computer with its conversation and checkout intact. A move or resume between Windows and a Linux or macOS computer keeps refusing, with a clear notice naming issue #1957. To see it working: in a Windows session, make an uncommitted edit, run `mj suspend <session>`, confirm the worker process is gone, resume, and send a prompt that asks about the earlier conversation; the agent remembers it and the edit is still in the checkout.


## Progress

- [x] Merge tools staging with the shared pinned read-only runner; retain both message integration and the raw launch baseline.

- [x] Merge integration: the upstream startup-cleanup logging test passes the recovery cancellation context to the extended cleanup entry point.

- [x] Fresh Create pins only the prepared Windows target; POSIX registration reloads after capacity, and a POSIX-to-Windows change returns to preparation. Fresh Create, Retry Launch, and interrupted-create replay read the current profile and other configuration through the same target overlay.

- [x] Round 24: admitted create replay rechecks its exact durable intent before mutation, sharing the failed-replay settlement check.

- [x] Master merge audit: phone Destroy records the typed destruction failure; failed-startup raw errors clear any previous lifecycle failure kind.

- [x] Fresh Windows Create carries its checked registration configuration into provisioning while loading current session state after lifecycle admission; its review finding was overridden by the parent.

- [x] Round 20: Retry Launch checks the recorded access settings using provisioning's shared comparison before preparing any host, including after a destination change.

- [x] Round 19: Windows Retry Launch refuses repointed access settings as POSIX does; stopped-proof local cleanup checks cancellation before each removal.

- [x] Round 18: a POSIX-to-Windows change during bootstrap replay settles that session after startup; startup-cleanup preparation follows daemon shutdown cancellation.

- [x] Round 17: interrupted-create failure settlement queues behind person actions in lifecycle admission; fresh Create prepares and registers against the same checked destination, re-preparing if the template changes.

- [x] Interrupted creates replay once from the bootstrap snapshot. Failed Windows preparation settles through failed-startup cleanup; handoff retains the intent.

- [x] Create recovery checks the prepared destination before lifecycle admission, and uses the checked controller for provisioning.

- [x] (2026-12-10 22:30Z) Reconnaissance (report: `.mj/agents/4f6d9df8b86e711e8d817cf586085b72/recon.md`, not checked in); cross-OS follow-up filed as #1957; plan written.
- [x] (2026-12-10 23:40Z) Plan revised after review by the MJ Advisor session (findings in `.mj/agents/27342692a3c8d865007f67dad37256ce/findings.md` of that session's clone) and reconnaissance of #1791 (`.mj/agents/a22b64e458b0ee714ce7ec4d80a97315/recon.md`). Move and recovery split out.
- [x] (2026-12-11) Milestone 1: capture and real-worker live-sync tests ported and passed natively on Windows; SQLite and large-append tests passed.
- [x] (2026-12-12) Milestone 2: Go raw-record and owned-root cleanups use the read-only host-store runner; native Windows cleanup tests cover long paths, read-only and absent files, stop-before-remove, sharing retries and runner markers. Managed-harness Milestone 2 is on master; the live SSH destroy, mirror and delta checks remain pending. Suspend preflight remains guarded until Milestone 3.
- [x] (2026-12-12) Round-13 cleanup policy follows Linux; unavailable startup pins still settle interrupted creates in both Provisioning and Disconnected.
- [x] (2026-12-14) Milestone 3 re-planned after the launch fence (09564fc26), Windows sub-agents (e940609d2) and mirror-only suspend landed (reconnaissance: `.mj/agents/6a042bc71c2192f2e3cd9d9f735002cc/m3-recon.md`, not checked in).
- [x] (2026-12-14, aa01c41f3 and 3c7979b3a) Prerequisite for Milestone 3: #2123 (Codex live sync on Windows fails its goal-migration checksum; suspend's final mirror sync is mandatory, so every Codex suspend fails).
- [x] (2026-12-14, c70695683) Milestone 3, slice A: the worker-binary stdin command (suspend preflight, blocker resolution, resume restore) and the retained-root check run on Windows through `targets.Operations`, without generic or gzipped SSH.
- [x] (2026-12-14, 004436c75) Milestone 3, slice B: the origin-delta records (read, write, clear, accepted-origin and Git origin check), the Windows worker identity and worker polling run on Windows through `targets.Operations` (`hel.exe` subcommands). Quiescence moved to slice Q; until it lands, Windows workers publish no suspend identity, so suspend stays refused on Windows.
- [x] (2026-12-14, 114d1fad3) Milestone 3, slice Q: Windows quiescence. The worker publishes its identity and receives the stop request, and the drain ends every member of its Job Object and of the borrowed sub-agents' jobs in the suspend scope. No marker scan and no checkout-holder check (owner decision 2026-12-14; holder check deferred to the Move plan, #2127).
- [x] (2026-12-14, 2d6e62917) Milestone 3, slice A2: the remaining generic SSH steps on suspend and resume (checkpoint upload, checkout position, build-id) run through `targets.Operations`; the Windows guard refuses any ssh or scp command that does not carry its host OS (the OS was lost when an attached checkout became a managed target).
- [x] (2026-12-14, 8c0d03642) Milestone 3, slice C: suspend and same-placement resume allowed on Windows (Move, cross-OS resume and own-placement orchestrators stay refused); preparation before admission; the idle parked auto-suspend no longer skips Windows; cross-OS refusal reworded and tested.
- [x] (2026-12-14, 51cfd9980) Milestone 3 live acceptance (Validation), with Claude Code and with Codex: passed; see Artifacts and Notes. The failed-first-launch retry was not checked live: no fault injection exists that avoids hand edits in the hel folder. A short Claude Code confirmation on the landed commit 8c0d03642 follows.
- [ ] Follow-ups filed when slice C landed (owner decision: land, fix separately): #2141 (resume moves the workspace before the controller's checks; also on master), #2143 (a local Windows target deleted mid-resume), #2144 (idle auto-suspend recovery skips the wake-target check; the rollback promised in the Decision Log entry about the idle parked auto-suspend is not yet kept for the restart case).


## Surprises & Discoveries

- Observation: `checkpoint.RemoveLaunchRecord` already reads Git output as bytes, validates the session ID and reports file removal errors, while tolerating failure to remove the empty session directory. A wrapper treats only a failed Git probe as a successful no-op, matching the POSIX cleanup's treatment of all `rev-parse` failures.

- Observation: the launch record captures initial refs, stash and worktrees. Without it, raw capture includes all local refs and stashes; Windows needs the same baseline as POSIX. Removal happens after worker teardown, so the Windows cleanup uses the daemon build in the host worker store because a session worker executable is not guaranteed to remain.

- Observation: the worker's live-capture code is already compiled for Windows. Its file name contains `unix`, but Go reads only a final `_<GOOS>` or `_<GOOS>_<GOARCH>` suffix as a build constraint, so `worker_runtime_unix_live_sync.go` has none.
  Evidence: `go/internal/worker/worker_runtime_unix_live_sync.go` has no `//go:build` line; its prepare, read and release handlers (around `go/internal/worker/worker_runtime_unix.go:4282`) contain no Windows refusal.
- Observation: most checkpoint tests already pass natively on Windows. `go/internal/checkpoint/snapshot_test.go` and `live_sync_test.go` have no build constraint, and foundev's comments on #1942 report all 304 checkpoint tests passing on the Windows lane. What is still Unix-only is `go/internal/worker/worker_runtime_unix_live_sync_test.go` (constraint at line 3) and `go/internal/sessionruntime/worker_client_live_sync_real_worker_test.go` (line 6).
- Observation: Move of a Windows session has no existing path. For a checkout attached on an SSH host (every Windows session), the client resolves a Move to in-place (the directory must already exist on the destination; `go/internal/client/target.go:103-129`, `go/internal/controller/controller_move_session_settle.go:523-529`) or to a daemon decision that Move refuses (settle :513-518); converting to a managed workspace is offered only when the previous target was local, and a managed workspace on a Windows target is refused (`go/internal/targets/targets_provision.go:139`, issue #1791).
- Observation: `restoreTargetPath` treats only a leading `/` as absolute and prefixes everything else with `~/` (`go/internal/controller/controller_resume_restore.go:345-355`), so a Windows path `C:\...` would become `~/C:\...`.
- Observation: Windows skips deleting the raw launch record (`go/internal/controller/controller_lifecycle.go:4221` and `4245-4249`, called at 3744 and 4185) because the launch never wrote one; enabling the record without fixing this leaks records.


## Decision Log

- Decision: before admission, Windows suspend, close and resume prepare only the pinned cleanup helper in each affected host's worker store, using Create's host inventory and recheck (`daemon/windows_cleanup_prepare.go`). Resume does not stage the session worker before admission; provisioning stages it inside the lifecycle operation.
  Rationale: a suspended session has no target and no worker root (suspend clears both), so a worker candidate staged before admission would need a speculative root that a concurrent destroy could remove, and an owner to carry it across admission. Windows Create already launches from the same state by preparing only the host helper, and POSIX resume stages the worker in provisioning, so Windows inherits that policy. Supersedes "and for resume the current worker candidate" in the earlier slice C text.
  Date/Author: 2026-12-14, parent.

- Decision (owner, 2026-12-14): Delete workspace no longer suspends its sessions; it refuses while the workspace has open sessions (c5b17c59b). Slice C therefore has no workspace-close preparation.
  Rationale: preparing Windows members inside a non-durable, multi-session close drew three of slice C's four P1 findings.
  Date/Author: 2026-12-14, owner.

- Decision (owner, 2026-12-14): resume decides the target configuration once (after admission and cleanup, before any workspace move) and re-reads only the session's own state afterwards; every slice C refusal happens before the move. Windows resume refuses when the target's connection settings (all SSH options, through `connectionKey`) changed since the session was suspended, because a different machine would be a Move.
  Date/Author: 2026-12-14, owner (review check-ins at rounds 6 and 9).

- Decision (owner, 2026-12-14): Windows suspend quiesces by ending every member of the worker's Job Object, and of each borrowed sub-agent's job in the accepted scope, except the draining worker itself. It does not scan for marked processes outside the jobs, and it does not refuse while an unrelated process holds a path in the checkout. This is a deliberate exception to "Windows inherits Linux policy".
  Rationale: a process cannot leave a Job Object that does not allow breakaway, so the jobs cover by construction what Linux needs its tree walk and marker scan for. The holder check only protects the saved copy: managed clones are refused on Windows (#1791), suspend keeps the user's checkout and in-place resume continues in it, so an outside write is not lost. Windows has no supported interface that lists the holders under a folder. Move restores from the saved copy, so the Move plan must add a holder check or an equivalent proof first (#2127); the Windows step is the named placeholder `checkWindowsCheckoutHolders`.
  Date/Author: 2026-12-14, owner decision recorded by parent.

- Decision: Milestone 3 is re-planned on current master. Suspend and resume keep the relay-based mirror path and the launch fence's stop, install and reset order; every generic or gzipped SSH step on those paths moves behind `targets.Operations` with a Windows form (`hel.exe` subcommands or the worker started with the Windows direct-command builder, no PowerShell, no gzip); preparation of the pinned helper and candidate happens before admission through the existing preparation function; the Windows refusal is narrowed by operation and placement. #2123 is a prerequisite, because suspend's final mirror sync is mandatory.
  Rationale: the launch fence, Windows sub-agents and mirror-only suspend landed after the first version of this milestone; reconnaissance found the remaining Windows gaps are all generic-SSH steps.
  Date/Author: 2026-12-14, parent.

- Decision (2026-12-11): the upstream startup-cleanup logging test supplies the shutdown context required by this track’s recovery entry point; this is a merge-only test adaptation.

- Decision: the previously unassigned archive-preview and container-upgrade daemon test fixtures use `SessionFailureKind` and clear the paired failure value when clearing its text, matching the merged typed-failure contract.

- Decision: fix master’s newly non-exhaustive `SessionFailureKind` switches in `core/state.go` while merging typed lifecycle failures; explicitly listing deferred cleanup preserves the existing default results and makes lint pass.

- Decision (2026-12-11, user): Windows Retry Launch refuses a repointed target as POSIX does, superseding the round-9 connection rewrite. Stopped-proof local cleanup checks cancellation before each removal; in-progress removal remains #2036.

- Decision (2026-12-11): the one-shot failure settlement uses the existing queue in `daemon_lifecycle.go` behind person requests; that previously unassigned file gains the admission option for this settlement. Fresh Create carries the checked target configuration into registration; a changed destination is prepared within the request before admission; preparation failure stops registration.

- Decision (2026-12-11, user): interrupted Windows creates replay once from the bootstrap snapshot, like Linux. Preparation failure settles through the existing failed-startup cleanup; handoff preserves the intent. A competing lifecycle cancels preparation, and the bootstrap owner waits for it before settling any remaining intent. This supersedes the round-10 periodic create-retry decision.

- Decision (2026-12-11): bind recovering create provisioning to the controller loaded after preparation and before lifecycle admission. If the destination changed, fail the single replay and settle its failed startup without admitting a create or recording a success.
  Rationale: a successful receipt for an attempt that did not provision can cause the durable retry to join that receipt forever.

- Decision: Windows inherits master's destroy policy: Force Destroy is best-effort per step, cancellation aborts, and sub-agent stop remains strict. Stopped Destroy keeps target teardown strict and raw-record cleanup warning-only. Cancellation is checked before local session data is deleted. This supersedes the round-9 and round-12 Windows-specific retention decisions below. Accepted consequence: Force Destroy may delete the record and checkpoints even when a reachable Windows worker could not be stopped, as on Linux. Download cancellation remains tracked by #2011.
  Date/Author: 2026-12-11, user.

- Decision (cleanup policy superseded by round 13; create failure settlement superseded by the one-shot decision above): helper cleanup failures on an unconfirmed Windows placement retain the session for retry, including a stopped session's raw launch record. Confirmed loss retains the existing warning behavior. Unavailable startup pins use the existing unfinished-provisioning failure owner for Disconnected creates with durable intents as well as Provisioning creates.
  Date/Author: 2026-12-11, parent after round-11 review.

- Decision (superseded by round 13): direct Destroy classifies a removed Windows placement before admission with the existing `PlacementNoLongerConfigured` owner and carries that evidence to the permit-checked destroy. Windows Resume remains refused. Settings > Machines offers Remove and Save; the refusal names this action and asks the user to retry Destroy.
  Date/Author: 2026-12-11, parent after lost-host path check.

- Decision (create retry superseded by the 2026-12-11 user decision above): interrupted create preparation failures leave the durable create intent for the existing startup-cleanup retry tick. A conditional store update records the failure and backoff without overwriting a changed lifecycle; the tick uses the existing per-session worker-preparation slot. Definitively unavailable pinned builds settle the existing startup failure. `store/database_session_create.go` owns the conditional intent update. Borrowed-worker teardown handles confirmed-loss failures one environment at a time and continues to reachable environments.
  Date/Author: 2026-12-11, parent after round-10 review.

- Decision (retention policy superseded by round 13; connection rewrite superseded by round 19): a confirmed lost placement permits best-effort destroy to report that placement's remote cleanup failure as a warning, including a missing pinned helper. Other placements, unconfirmed loss, cancellation and local database failures retain the session. Retry Launch and interrupted-create replay prepare the recorded retirement hosts and prospective owned Windows destination before admission. A changed destination is prepared again and the checked controller configuration is carried into provisioning; failure to prepare the destination stops the attempt before reservation. After retiring the old owned placement, `controller_provisioning.go` replaces its recorded Windows SSH connection with the selected destination and clears the old host's tool-cache placement; its other access settings still pass the existing comparison.
  Date/Author: 2026-12-11, user and parent after round-9 review.

- Decision (Force Destroy retention superseded by round 13): tag the two remote errors returned by the tools-owned `stopWorkersInEnvironments` with their environment and worker, preserving messages and causes, so a borrowed child's destroy can identify the matching lost placement. Other-host and database failures still propagate for strict cleanup.
  Date/Author: 2026-12-11, parent ownership ruling.

- Decision: all phone actions check accepted cancellation before dispatch, including the early Destroy, Move, Resume and Suspend branches. An acknowledged Destroy cancelled before dispatch leaves the session and its files intact. The cross-platform regression is in the new `phone_action_cancellation_test.go`.
  Date/Author: 2026-12-11, parent after round-8 review.

- Decision (Force Destroy retention superseded by round 13): raw launch cleanup and its preparation use the durable environment placement, with the session's recorded target as the legacy fallback; neither uses the current template as the destination. This corrects both Windows and POSIX SSH cleanup. Missing or unusable pinned Windows workers carry the existing cleanup-required classification and restart guidance for strict callers. Create and failed-launch Resume preparation share the lifecycle control's cancellation with their subprocesses.
  Date/Author: 2026-12-11, parent after round-7 review.

- The existing raw-launch lifecycle fixture in `controller_lifecycle_tests_b2_test.go` now supplies its recorded local placement, matching the durable placement required by cleanup.

- Decision: every cleanup preparation uses the store's ensure operation before admission. It verifies and refreshes an existing entry under the store lock, so ordinary collection cannot remove an aged, unlinked build between preparation and cleanup. Publication follows a confirmed miss; no new pin is introduced.
  Date/Author: 2026-12-11, parent after review.

- Decision (missing-helper retention superseded by round 13): phone Destroy keeps immediate acceptance and never prepares a worker. A confirmed missing helper settles the affected session into Error with translated guidance to destroy from the desktop app or command line, which prepare first. If child cleanup fails before the controller's destroy step, settle the parent with the existing failed-destroy mechanism too. Workspace suspend refuses Windows before host contact. The single daemon-owned destroy path remains tracked in #2016.
  Date/Author: 2026-12-11, user at the round-6 review check-in.

- Decision: cleanup preparation and read-only execution choose the same startup-pinned source and digest. Ensure the host entry by digest first; only a confirmed miss materializes that source. An absent pin reports the captured startup failure and restart guidance; it is not re-resolved later.
  Date/Author: 2026-12-11, user and parent at the round-6 review check-in.

- Decision: while Windows suspend is refused before cleanup, no suspend path prepares a Windows helper. Milestone 3 adds preparation before admission together with Windows suspend, including parent and workspace closes.
  Date/Author: 2026-12-11, parent after tracing workspace close.

- Decision: interrupted Windows create, close and destroy recovery prepare only after startup recovery releases its admission, and cancel preparation on handoff so the durable intent remains for the next daemon. Failed-create startup cleanup uses the existing per-session worker-preparation slot to deduplicate background work before its read-only cleanup admission. Windows suspend, including an interrupted close, refuses locally before any host preparation and names `mj destroy <session>` as the available action; a regression checks the interrupted record can be destroyed. The narrow scheduling changes in `daemon_process_run.go` and `daemon_create.go` preserve the existing recovery owners and the plan-owned suspend gate.
  Date/Author: 2026-12-11, parent after cleanup review.

- Decision: prepare the daemon's Windows build before lifecycle admission for destroy and its owned child and retired hosts, and before creation so failed-create cleanup can run even when no session executable exists. The store ensure operation checks the helper and refreshes its age; only a confirmed miss permits publication. An unlaunchable existing image may incur an extra upload, whose publication then reports the access error. Transport failures and started-but-incomplete commands never trigger publication. After admission cleanup only reads the store.
  Date/Author: 2026-12-11, parent.

- Decision: `daemon_create.go`, `daemon_process_run.go`, `server_runtime_run.go`, `controller_environment.go`, `core/upgrade.go`, translation catalogs, and new daemon/workerstaging preparation helpers are needed to publish before admission, including recovery and failed creation. Extend the existing `ControlWorkerStager` boundary for read-only store operations; coordinate the upgrade track's local-owner additions on that same boundary. Replace the obsolete PowerShell cleanup test with exact-path, stopped-proof, stop-before-remove and sharing-retry coverage.
  Date/Author: 2026-12-11, parent and implementer.

- Decision: Mjolnir sends no PowerShell to Windows targets; use direct programs or Go worker subcommands. The interactive user shell is outside this rule.
  Date/Author: 2026-12-10, user.

- Decision: run raw launch record cleanup and exact owned-root cleanup in Go with the current daemon build from the host worker store. A running Windows image cannot be deleted, so no temporary pin is needed. Cleanup paths use the already-published build without publication or waiting for the store lock; prepare it before admission on main paths. The shared runner recognizes `hel-run-start` before work and `hel-run-exit: <n>` on completion, strips both markers and never retries a started operation. This replaces the PowerShell script after three non-clean reviews exposed Windows path, error, and encoding fragility.
  Date/Author: 2026-12-10, user after Milestone 2 review check-in.

- Decision: refuse all Move operations with a Windows endpoint, including same-target and Windows-to-Windows, before state changes; explain that same-target suspend/resume is supported. Move still uses POSIX commands.
  Date/Author: 2026-12-11, parent after advisor review.
- Decision: resume under a different profile or harness is in scope. Trace and port cross-harness target operations, and validate Claude-to-Codex resume with checkout edits. If disproportionately large, report scope to parent before implementing.
  Date/Author: 2026-12-11, parent after advisor review.

- Decision: use the Windows volume serial and full 128-bit file ID from the open file as the append-log identity. The former non-Unix implementation supplied no identity, forcing every append to transfer in full.
  Date/Author: 2026-12-11, implementer.

- Decision: use the one live, incremental checkpoint mechanism that POSIX sessions use (worker capture, bulk relay of changed ranges, daemon publication). Add no quiescing step and no separate full-snapshot path for Windows.
  Rationale: the repository owner's standing rule for checkpoints is "live, one mechanism, deltas" (`.agents/plans/live-delta-checkpoints.md`).
  Date/Author: 2026-12-10, parent session.
- Decision: this plan delivers checkpoints and same-target suspend/resume. Move to another Windows host and recovery onto another host are a separate plan, written after this one's Milestone 3 lands, combined with issue #1791 (managed workspaces and clones on Windows). That plan needs managed-workspace provisioning on Windows, a new resume decision that converts a remotely attached checkout to a managed workspace, and a durable record of each managed target's operating system.
  Rationale: the advisor's review and the #1791 reconnaissance showed Move has no path without that work, and it touches this plan's files, so it follows this plan rather than running beside it.
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: every path between a Windows host and a POSIX host keeps the existing refusal, reworded so it says what is unsupported, why, and what the user can do instead (for example, resume on a Windows target), and names issue #1957.
  Rationale: line endings, executable bits, symlinks, names one side cannot represent, and absolute paths inside harness state have not been proven across operating systems; a silent loss of bytes would be worse than a clear refusal.
  Date/Author: 2026-12-10, parent session.
- Decision: a Windows session's checkout follows the existing POSIX rules for an "attached" checkout (a session working directly in the user's own directory, `core.CheckoutAttached`). Suspend exports it with the origin-delta raw policy (`go/internal/controller/controller_lifecycle.go` around 1058); in-place resume validates and reuses the existing directory and never restores over it (`go/internal/controller/controller_resume_in_place.go` around 611). Cleanup and rollback never delete an attached checkout.
  Rationale: Windows sessions are always attached today, and the POSIX rules already protect the user's directory.
  Date/Author: 2026-12-10, parent session.
- Decision: the Antigravity workspace URI item of #1942 is out of scope; Antigravity is not supported on Windows workers until issue #1825.
  Date/Author: 2026-12-10, parent session.
- Decision: before this plan lifts the Windows resume refusal (`EnsureSupportedOnWindowsTarget`, `go/internal/controller/controller.go`), Resume's worker root reset (`resetWorkerRoot`, `go/internal/controller/controller_resume_restore.go`) must fence any earlier launch from that root. Use the launch identity of issue #1981 or an equivalent fence. Add a native test in which a launch paused before it takes `worker.lock` races Resume, and show that only the launch Resume made can own the root.
  Rationale: the upgrade track found that a Windows worker launched in the background counts as dead until it takes `worker.lock`. A relaunch on the same root is safe, because Windows refuses to delete a lock file another process holds open, so every launch contends for the same file. Resume, however, resets the root before it stages the new worker. An earlier launch that has not yet taken the lock could then run against the reset root, possibly with an older binary or launch arguments. The upgrade track leaves Resume unfenced because Resume is refused on Windows today.
  Date/Author: 2026-12-10, parent session.
- Decision: Milestone 3 comes after the launch fence (#1981) and after Windows sub-agents (Milestone 1 of `.agents/plans/target-operations-owner.md`, #2051). When Milestone 3 starts, the daemon's automatic suspend of idle parked children (`go/internal/daemon/daemon_idle_parked_suspend.go`) must check both "suspend" and "resume" support before it acts on a Windows placement, because it relies on `send_message` and mailbox delivery to resume the child. Milestone 3 must also verify on Windows that a suspend refused by its precheck leaves the child parked and notifies the parent once, checkpoint and teardown, rollback after a post-restart refusal keeping `parked_at`, and resume through `send_message` and the mailbox. Once the skip is no longer needed, remove the Windows skip map and its debug branch in that file.
  Rationale: owner's order of 2026-12-12 ("fence, then sub-agents, then M3"), and the owner's note on #1795 about idle parked auto-suspend.
  Date/Author: 2026-12-12, owner and parent.


## Outcomes & Retrospective

None yet.


## Context and Orientation

Read `AGENTS.md` at the repository root first, especially "Control plane and data plane" and the testing rules.

Mjolnir's daemon (`go/internal/daemon`, `go/internal/controller`) owns session records and lifecycle operations (checkpoint, suspend, resume, Move, recovery). Each session's worker (`mj-worker`, `go/internal/worker`) runs on the target and owns the relay journal (its durable log of messages to the daemon) and the capture side of checkpoints. On a Windows target the worker is `hel.exe`, run from `%USERPROFILE%\.local\share\hel\workers\<session>\hel.exe`, launched inside a Windows Job Object and stopped by terminating that job. The session's staged profile home is `...\hel\profiles\<session>` (`go/internal/core/targets.go:5175-5184`, `go/internal/targets/targets_profile_home.go:48-61`).

How checkpoints work today: the session manager (`go/internal/sessionruntime/session_manager_actor.go:135,654-710`) serializes mirror syncs and negotiates the relay version; `session_manager_live_sync_run.go:176-205,254-357` asks the worker to prepare a capture, reads the changed ranges over the bulk relay, materializes and publishes them, then releases the capture. On the worker, `worker_runtime_unix_live_sync.go:68-280,370-427` prepares files and Git state with Go file operations and the local Git (`checkpoint.SystemGit`), not remote shell or `tar`. `go/internal/checkpoint/snapshot.go` around 3659 is the live Git capture; `go/internal/checkpoint/live_sync*` holds the delta engine. The final capture of suspend goes through the same mechanism (`controller_lifecycle.go:745,2196`). An ordinary stopped resume resets the worker root and profile and restores selected artifacts from the mirror (`go/internal/controller/controller_resume_restore.go:190-213, 394-400`); suspend deletes both roots (`go/internal/targets/targets_cleanup.go:149-156`, which already has a Windows cleanup command). The destination worker runs its `restore-checkpoint` command (`go/internal/worker/checkpoint.go:429`), which calls `checkpoint.RestoreCheckpointWithNativeState` (`go/internal/checkpoint/checkpoint_restore.go:89,231,908`).

The risky part of resume is the harness's own state. Claude Code keeps transcripts in a directory named after the working directory, with every non-alphanumeric character replaced (`go/internal/checkpoint/checkpoint_harness_paths.go:267-279`), and restore relocates those names (`checkpoint_restore.go:1365-1376`). Nobody has compared that with what real Claude Code or Codex writes for a `C:\...` working directory.

The Windows refusals and gaps to handle: the central operating-system check in `go/internal/controller/controller.go:899-917`, used by checkpoint export (`controller_checkpoint_mirror_source.go:323`), checkpoint and suspend preflight and execution (`controller_lifecycle.go:1307,1752,1956`), Move prepare and commit (`controller_move_session_prepare.go:31,519`), controller resume (`controller_resume_session.go:172`), daemon suspend (`go/internal/daemon/daemon_close.go:635`) and daemon resume (`go/internal/daemon/daemon_resume.go:345`); the daemon's resume handles a failed first launch before checkpoint resume (`daemon_resume.go:315-339`), and that order must stay. `go/internal/targets/targets_worker_daemon.go:413` refuses clearing relay state and `:500` refuses an in-place root reset on Windows. The raw launch record (a checkpoint baseline) is suppressed for Windows at `go/internal/workerlaunch/worker_launch.go:1080`, and its deletion skipped at `controller_lifecycle.go:4221, 4245-4249`. POSIX commands on the resume path include `restoreTargetPath` (`controller_resume_restore.go:345-355`) and `mkdir -p` (`controller_resume_restore.go:379-389`); find any others by running the path live. A Windows target refuses generic POSIX command builders (`go/internal/core/targets_windows_ssh.go` classifies builder kinds, not programs, so a new worker subcommand needs no change there); that file also provides the Windows direct-command and PowerShell encoded-command builders. `ControlScript.MapScript` (`targets_worker_daemon.go:157-160`) drops a control command's Windows form when it composes a script, so never compose scripts for a Windows target. The worker's subcommands are declared and dispatched in `go/internal/workerbin/cli.go` and `go/internal/workerbin/main.go`.

Windows facts that matter here (from `.agents/plans/native-windows-worker-mvp.md`): raw binary data passes through Windows OpenSSH unchanged, but PowerShell 5.1 reading standard input stalls after about 4 KiB, which is why uploads use `C:\WINDOWS\system32\tar.exe`; `cmd.exe` expands `%VAR%` even inside quotes and limits a command line to 8,191 characters; PowerShell does not stop on a failing native command unless `$LASTEXITCODE` is checked. Prefer streaming through `hel.exe` itself and the existing bulk relay.

The Windows test computer is `jbell@minastirith.lan` (Windows 11 x64, OpenSSH 9.5 with `cmd.exe` as default shell, Git for Windows, no Go).


## Parallel work and file ownership

This plan is one of four carried out at the same time by different implementers, each in its own Git worktree: this plan (#1795), `.agents/plans/windows-worker-mjolnir-tools.md` (#1798 and #1796), `.agents/plans/windows-worker-managed-harnesses.md` (#1792), and `.agents/plans/windows-worker-upgrade.md` (#1793).

This plan owns the operating-system check in `go/internal/controller/controller.go` (899-917) and its call sites; `controller_lifecycle.go`; `controller_checkpoint_mirror_source.go`; `controller_resume_*.go`; `go/internal/daemon/daemon_close.go`; `go/internal/daemon/daemon_resume.go`; the relay-clearing and root-reset code in `go/internal/targets/targets_worker_daemon.go` (around 413 and 500); `go/internal/targets/targets_cleanup.go` except borrowed-child cleanup (around 259), which the tools track owns; the live-sync code in `go/internal/worker/worker_runtime_unix_live_sync.go` and `go/internal/checkpoint/live_sync*`; and the raw launch record gate at `go/internal/workerlaunch/worker_launch.go:1080`. `go/internal/workerbin/cli.go` and `main.go` are shared with the upgrade track: add only your own subcommand declarations and dispatch entries. Do not edit `go/internal/checkpoint/snapshot*.go` (including `snapshot_test.go`) or the restore-fidelity code that foundev is changing for #1942; if you find a defect there, describe it in a comment on #1942. The upgrade track owns `go/internal/controller/controller_worker_restart.go` and worker staging; reuse its stop and launch primitives. Do not edit the Windows notice in `go/internal/controller/controller_worktree.go`; the tools track owns it. Leave `controller_move_session*.go` to the later Move plan except where the operating-system check's call sites are.

No fake harness can stand in for a real one on Windows: the only Go fake bridge depends on the host-`PATH` launch that the managed-harness track deletes. Write code and native tests now; run this plan's live checks once that track's Milestone 2 is on `master`. Never install a harness or bridge on `minastirith`'s `PATH`. Merge conflicts in shared files are resolved by whoever pushes second.


## Plan of Work

Milestone 1 finishes proving capture on Windows. Port `go/internal/worker/worker_runtime_unix_live_sync_test.go` and `go/internal/sessionruntime/worker_client_live_sync_real_worker_test.go` so they run on Windows: remove each Unix build constraint that exists only because of a fixture, and make the fixture portable. Run them natively, together with the SQLite page-delta and large-append tests in `go/internal/checkpoint/live_sync_test.go` (around 174 and 277), and fix any platform defect they find. If no existing test reads ranges larger than 64 KiB and then a later delta from a real worker capture, add one.

Milestone 2 enables running checkpoints. Narrow the operating-system check so that a Windows source with a Windows (or no) destination passes, and remove the checkpoint refusal at its call sites in `controller_checkpoint_mirror_source.go` and `controller_lifecycle.go`. Find out what the raw launch record (`worker_launch.go:1080`) records and whether a Windows checkpoint baseline needs it; if it does, remove the gate and make its deletion at `controller_lifecycle.go:4221` and `4245-4249` run on Windows too. Prove live that a Windows session's mirror is published and that a later edit produces a delta, not a full copy.

Milestone 3 enables suspend and in-place resume on the same Windows placement. Three things changed since this paragraph was first written: suspend now publishes a verified workspace mirror through the worker relay instead of capturing an archive, and resume synthesizes a transient archive from that mirror (`live-delta-checkpoints.md`); the launch fence owns the stop, install and locked reset order in `restoreIntoTargetRun` (`controller_resume_restore.go`), which must be kept, not duplicated; and `targets.Operations` (`go/internal/targets/target_operations.go`) is now the one owner for target-side steps, with `prepareWindowsBeforeAdmission` for preparing the pinned helper outside admission. The relay-based steps (final sync, transfers, worker stop) already work on Windows. What does not is every step that sends a generic or gzipped command over SSH, which Mjolnir refuses for Windows. Slice A routes the worker-binary stdin command (`sessionruntime/checkpoint_transfer.go`: suspend preflight and blocker resolution in `controller_lifecycle.go`, and the resume restore command) and the retained-root `test -d` in `controller_resume_in_place.go` through `targets.Operations`: on Windows the installed or pinned `hel.exe` started with the Windows direct-command builder, without gzip, and in process for local Windows; POSIX keeps its commands unchanged. Slice B gives the origin-delta record batch (`controller_lifecycle_origin_delta.go`: read, write, clear, the accepted-origin and Git origin test), quiesce, the identity check and worker polling Windows forms as `hel.exe` subcommands behind `targets.Operations`. Slice C narrows `EnsureSupportedOnWindowsTarget` (`controller.go`) by operation: suspend and resume to the same recorded Windows placement pass; Move, a cross-OS resume and own-placement Windows orchestrators stay refused; all call sites (preflight in `controller_lifecycle.go`, suspend entries, `daemon_close.go`, `daemon_resume.go` with the failed-launch retry kept first) follow the one decision. It prepares the pinned cleanup helper on each affected host before admission, following Windows Create (`prepareWindowsCreateHosts`: recorded hosts plus, for resume, the prospective destination built from the target template, rechecked after preparation); the session worker itself is staged during resume provisioning inside the lifecycle operation, as on POSIX and in Windows Create; lets the idle parked auto-suspend include Windows, rewords the cross-OS refusal per the Decision Log, and adds the refusal tests. Check native harness state as before: in a live Windows session with real Claude Code, then Codex, list the directories each harness writes for the session's `C:\...` working directory, compare them with `checkpoint_harness_paths.go` and `checkpoint_restore.go`, and fix any mismatch before claiming resume works. Follow the attached-checkout rules in the Decision Log; resume keeps the user's checkout and does not restore repositories. Prove it live (Validation).


## Concrete Steps

Work in your own worktree, created once from the repository root (no new branch; a detached worktree):

    cd /home/jonathan/Projects/mjolnir/.mj/clones/68dca3b00a2dc2768c9e8bf23a9c0eff
    git fetch origin
    git worktree add --detach .mj/worktrees/win-suspend origin/master
    cd .mj/worktrees/win-suspend

Run every `ssh`, `scp`, `curl`, `gh` and `go test` command outside the restricted sandbox (with escalated permissions). If you cannot escalate, stop and report that to the parent.

Fast checks on Linux, from `go/`:

    scripts/go-dev build ./...
    scripts/go-dev test ./internal/checkpoint ./internal/controller ./internal/daemon ./internal/worker ./internal/sessionruntime -run '<filter>' -count=1
    scripts/go-dev vet ./internal/checkpoint ./internal/controller ./internal/daemon ./internal/worker ./internal/sessionruntime ./internal/targets
    GOOS=windows go vet ./internal/checkpoint ./internal/controller ./internal/daemon ./internal/worker ./internal/sessionruntime ./internal/targets
    GOOS=darwin go vet ./internal/checkpoint ./internal/controller ./internal/daemon ./internal/worker ./internal/sessionruntime ./internal/targets
    gofmt -l internal/
    mise exec -- golangci-lint run ./...

Native Windows tests (no Go on `minastirith`): build one test binary per package, from `go/`:

    GOOS=windows GOARCH=amd64 go test -c -o bin/wintest/worker.test.exe ./internal/worker
    GOOS=windows GOARCH=amd64 go test -c -o bin/wintest/sessionruntime.test.exe ./internal/sessionruntime
    GOOS=windows GOARCH=amd64 go test -c -o bin/wintest/checkpoint.test.exe ./internal/checkpoint
    ssh jbell@minastirith.lan "mkdir %TEMP%\mj-win-suspend-1"
    scp bin/wintest/*.test.exe jbell@minastirith.lan:AppData/Local/Temp/mj-win-suspend-1/
    ssh jbell@minastirith.lan "cd /d %TEMP%\mj-win-suspend-1 && worker.test.exe -test.run \"LiveSync\" -test.v -test.count=1"

Copy each package's `testdata` directory too when it has one, and run each binary with a filter naming the tests you mean (for the checkpoint package, include the SQLite page-delta and large-append tests). Check that each filter ran tests. Delete the scratch directory afterward.

A Windows worker for live tests:

    cd go
    scripts/build.sh
    GOOS=windows GOARCH=amd64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT="$PWD/bin/windows" scripts/build.sh
    cp bin/windows/mj-worker.exe bin/mj-worker-x86_64-pc-windows-msvc.exe

(the daemon looks for `mj-worker-<triple>.exe` beside `mj`; `go/internal/workerstaging/worker_binary_binary_source.go:163-170`). Use an isolated instance named `win-suspend` for every live command, with the session shell's overrides cleared:

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance win-suspend ...

Add a bare SSH target for `jbell@minastirith.lan` with `os = "windows"` to that instance's `config.toml` (keys in `go/internal/core/config_targets.go`; `.agents/plans/native-windows-worker-mvp.md` Milestone 4 shows the target used before), and, for the cross-OS refusal test, a Linux target (localhost). Use a scratch Git repository under `%TEMP%` with a local bare repository as its `origin`. Use the user's real profile names for Claude and Codex; never create a second profile name pointing at an existing login. Stop the instance's daemon when done and confirm its process exited.

Other tracks use `minastirith` at the same time with their own instance names. Never delete anything under `%USERPROFILE%\.local\share\hel` by hand; remove your sessions with `mj destroy`.

Commit each milestone in the worktree when its checks pass, then call `request_review` for the worktree root. Fix findings you agree are real. If you believe a finding should be declined, send the parent your reason and wait for its decision before calling `override_review`. After a clean review, push with `git push origin HEAD:master`. If the push is rejected, run `git fetch origin && git merge origin/master`. A merge without conflicts may be pushed after you rebuild and rerun your focused tests; a merge in which you resolved conflicts or edited anything needs `request_review` again before the push hook accepts it. Never rebase and never skip hooks. After a push that changes Windows code, dispatch the native lane: `gh workflow run go-windows.yml --ref master -f isolate="./internal/checkpoint ./internal/worker ./internal/sessionruntime ./internal/controller"`. If three review rounds in a row are not clean, stop and report to the parent; do not request a fourth. Update this plan's living sections in the same commits as the work they describe.

Interface text: refusal and notice strings the daemon writes stay plain English strings for now (daemon-written text is not yet translated; `.agents/plans/interface-languages.md` Milestone 6). Anything you add to the TUI, CLI or web viewer must use `l10n` as `AGENTS.md` "Interface text" describes, with every catalog filled in the same commit.


## Validation and Acceptance

Milestone 1 is accepted when the ported worker and session-runtime live-sync tests and the named checkpoint tests pass natively on `minastirith`.

Milestone 2 is accepted when, in a live Windows session in `win-suspend` running the managed harness, the daemon publishes a mirror (the session's checkpoint status shows a recent sync) and a one-line edit afterward produces a sync that transfers only changed ranges (the daemon log reports the sizes).

Milestone 3 is accepted with this live run, once with Claude Code and once with Codex: in a Windows session whose checkout has a network `origin` (a clone over HTTPS; SSH targets refuse a local-path remote), send "Remember the word PELICAN", make an uncommitted edit to a tracked file, run `mj --instance win-suspend suspend --session <id>`, and confirm the session's worker and every descendant process exited (record their PIDs first; other `hel.exe` processes on the host may belong to the user's own Mjolnir); edit an unrelated file in the checkout by hand; restart the isolated daemon; resume the session; ask "What word did I ask you to remember?" and get PELICAN; confirm both edits are present and nothing else in the checkout changed (`git status` and a byte comparison of the edited files). Also confirm a resume whose first launch is made to fail is retried and succeeds (only with a fault injection that needs no hand edits in `%USERPROFILE%\.local\share\hel`), and that resume between the Windows target and the Linux target is refused in both directions before any state changes. An attached checkout can only resume on the machine that holds it, so the refusal is the attached-checkout one, which names where the checkout lives. Record the harness-state comparison in Artifacts and Notes.


## Idempotence and Recovery

Live tests use only the isolated instance and scratch directories under `%TEMP%`, which can be deleted and recreated. If a session is left broken, destroy it with `mj --instance win-suspend destroy <id>`. A scratch repository's `origin` is a local bare repository, so no push leaves the Windows computer. Stop the isolated daemon at the end.


## Artifacts and Notes

- POSIX raw-record cleanup: missing directory and any failed Git probe (including not a repository) return success; an absent record returns success; a present record is removed. The POSIX script's final `rmdir ... || true` also masks an `rm` failure. Windows deliberately reports deletion failures, as requested in review, instead of masking them; a non-empty session directory is retained. Native scratch tests passed: missing directory, not a repository, absent record, present record and other Git failure exit 0; a record held without FILE_SHARE_DELETE exits 1.

- Windows raw launch cleanup: a Go worker subcommand resolves Git common directory from bytes and removes the record with Go file operations. Native tests cover a long record path, non-ASCII common directory and a locked record. The Windows native owned-root and runner-marker tests pass on minastirith; live destroy over SSH remains pending. Startup recovery tests exercise a missing helper with a blocked fake-SSH upload, cleanup after startup, durable retry after handoff, and suspension refusing before any host command.

- On minastirith, an aged, unlinked store entry survives actual store collection after preparation and runs the owned-root cleanup. A daemon-level destroy regression drives collection between preparation and cleanup and confirms the session is removed.

- Round-10 native tests passed for raw and owned-root cleanup, sharing failures, store preparation and lost-placement destroy. The create-recovery regressions exercise absent and old recorded targets, a configured independent child, and destination changes after preparation for both Retry Launch and startup replay; each failure after reservation removes the prepared destination's owned roots.

- Create-recovery tests exercise a preparation that fails then retries after its backoff and an unavailable pin that becomes a visible startup failure. Destroy cancellation tests preserve local session data after cancellation during remote cleanup.

- Native Windows tests and daemon inventory tests exercise recorded SSH placements after a target template is repointed or removed, for Windows and POSIX. A missing startup pin leaves a Windows session in Error with restart guidance; a cancelled phone create stops a blocked worker upload.

- Phone destroy does not publish a helper; Force Destroy follows the same best-effort cleanup policy as Linux. A failed strict child stop still settles the parent through the existing failure path.

- Native minastirith: `TestMultiRepoLiveSyncWorkerPrepareReadReleaseRealFiles`, `TestFinalLiveSyncRealWorkerBulkPublishesAndDisconnectReleasesStaging`, `TestLiveSyncSqlitePageDeltaReconstructsALiveWalSnapshot`, and `TestLiveSyncLargeAppendReadsOnlyTailAndNewBytes` passed.

Record here the target-side commands given Windows forms, the harness-state directory comparison for Claude Code and Codex, the native test output, and short transcripts of the live acceptance runs.


- Milestone 3 live acceptance, 2026-12-14, revision 51cfd9980, instance `win-suspend`, host `minastirith` (evidence: `.mj/agents/1ab6627cc4d6d5d3e9465ab30434444b/report-accept3.md`, not checked in). Claude Code and Codex each: PELICAN remembered, tracked edit, suspend with the worker and all descendants exited (Claude: worker plus 9; Codex: worker plus 8), an edit while suspended, daemon restart, in-place resume recalled PELICAN, `git status` and both file hashes unchanged. Cross-OS: Windows to `localhost` refused with "this session opens C:\...\codex on jbell@minastirith.lan; resume it on a bare target on that host"; a local attached directory to `windows` refused with "... on this machine; resume it on a local bare target"; both session records byte-identical before and after. Failed-first-launch retry: not checked (no safe fault injection).

- Harness state for a `C:\...` working directory: Claude Code wrote `projects/C--Users-jbell-AppData-Local-Temp-mj-m3-accept3-claude/<id>.jsonl`, matching `ClaudeProjectSlug` and the `NativeSessionDirs` in `checkpoint_harness_paths.go`; Codex wrote `sessions/2026/12/14/rollout-<time>-<id>.jsonl`, covered by `sessions`/`archived_sessions`. Codex's profile also holds SQLite databases this comparison did not inspect; resume did not need them.

- Earlier acceptance attempts each stopped on a real defect that review had not caught: the checkpoint specification upload used generic `scp`, a shell command reached Windows past the guard (the target OS was lost converting an attached checkout to a managed target), and the attached checkout's folder name was taken with Linux path rules so the archive held `C:\...\repo` as a relative path. Each now has a test: the lifecycle audit (`daemon/windows_lifecycle_audit_test.go`) refuses any generic shell, scp or gzip command and asserts `RelativeDestination == "checkout"`, and `TestWindowsAttachedMirrorArchiveRestoresWithoutChangingCheckout` restores a real archive natively.

## Interfaces and Dependencies

The cleanup subcommands accept exact owned paths (files or directories) and use the shared host-store runner; they do not name an attached checkout. The runner requires start and exit markers supplied by `worker --hel-run`.

At the end of this plan the operating-system check in `go/internal/controller/controller.go` refuses only paths that cross between Windows and POSIX (with a message naming #1957) and every Move with a Windows endpoint (until the later Move plan); the suspend, resume and checkpoint paths have no other Windows refusal; `restoreTargetPath` handles Windows paths. No new Go package is created.


Revision note (2026-12-10, first version): written by the parent session from the Track A reconnaissance and the parent's reading of the attached-checkout code.

Revision note (2026-12-10, second version): folded in the MJ Advisor review and the #1791 reconnaissance. Split Move and recovery into a later plan combined with #1791, because Move of an SSH-attached checkout has no existing path; removed the unsafe two-names Move test; narrowed Milestone 1 to the tests still compiled out and fixed its recipe; added the raw launch record leak, `restoreTargetPath`, `mkdir -p` and the native harness-state comparison; moved borrowed-child cleanup to the tools track; named `go/internal/workerbin` for subcommands; corrected the allowlist wording and noted `MapScript`; removed the fake-harness option and tied live checks to the managed-harness track's Milestone 2; added the darwin vet and lint checks, the re-review rule for conflict merges, and the interface-text rule.
