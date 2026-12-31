# Resume an attached session in another directory after its working directory is deleted (#2429)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is stored at `.agents/plans/resume-deleted-working-directory.md` and must be maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

When a user stops an attached session (a session running directly in a user-managed directory on a local bare or SSH bare target, rather than a Mjolnir-managed workspace clone) and later deletes that directory—for example, removing a Git worktree after merging a pull request—Mjolnir currently refuses `Resume` until the exact old path is recreated. Even though the conversation history and saved recovery copy still exist, the user hits a dead end.

After this work is complete, a user resuming a stopped attached session whose recorded working directory is confirmed missing can pick another existing directory on the same target across the CLI (`mj resume`), the TUI Resume wizard, and the Web Resume modal. Mjolnir validates the chosen directory with the same bare-target validator used for new sessions (including SSH POSIX and SSH Windows targets), optionally offers to apply saved uncommitted tracked edits from the verified recovery copy into the chosen directory safely without clobbering existing files, persists the new working directory transactionally with Resume acceptance, and tells the resumed agent that its working directory changed (and whether saved edits were restored).

A user can observe this end-to-end by deleting an attached session's working directory after suspending it, running `mj resume --session <id>` to receive structured guidance naming the missing directory, and then resuming via `mj resume --session <id> --project-directory <new-dir>` (optionally with `--restore-uncommitted-edits`), or by completing the same flow interactively in the TUI Resume wizard or Web Resume modal.

## Progress

- [x] (2026-12-30 15:40Z) Owner approved option `allow_new_dir_with_restore` on decision card `dec_b2805b69fa9dd6cc8624e57521f25118`: allow choosing another existing directory on the same target plus optional opt-in restore of saved uncommitted tracked edits across CLI, TUI, and web.
- [x] (2026-12-30 15:42Z) Completed read-only reconnaissance across `#2416` commits, Resume preflight, controller restore/repair, target directory validation, recovery-copy snapshot/patch storage, agent prompt context, CLI, TUI, and web surfaces.
- [x] (2026-12-30 15:45Z) Authored this ExecPlan (`.agents/plans/resume-deleted-working-directory.md`) splitting delivery into three independently pushable slices.
- [x] (2026-12-30 16:45Z) Owner approved `stopped_plus_retained_handoff` on decision card `dec_916c877f796f086622e4f21391561a20`: stopped attached sessions use native restore + `ParkedMove` launch notice; retained Error/kept-target attached sessions stop any live worker first, stage the replacement directory and `resume-parent-recovery.json` receipt before publishing the new path, and deliver a compacted transcript handoff (clearing the old native session ID so the worker starts a fresh conversation in the new directory).
- [x] (2026-12-30 22:30Z) Milestone 1 (Slice 1) landed on `origin/master` at `56439563ac` (reviewed HEAD `5ec2ec30c4`): shared missing-directory eligibility, transactional working-directory rebind (stopped + retained attached routes), dedicated `core.ResumeDirectoryLaunch` startup notice delivery (separating directory replacement from `ParkedMoveLaunch` so `worker/launch_state.go` stays Move-exclusive), two-slot `Previous` handoff receipt preservation across consecutive rebinds, and CLI `--project-directory` support. Validated with 10,294/10,294 full non-race tests across all 13 touched packages.
- [x] (2026-12-30 23:22Z) Milestone 2 (Slice 2) landed on `origin/master` at `043a4b7a26` (`b16fafab9a`..`9507d60031`, merged cleanly above `896463fd6c`): `--restore-uncommitted-edits` CLI/API/controller/checkpoint support, private bare-repo `HEAD -> W` tracked-edit derivation with local object alternates and authenticated GitHub prerequisite fetches, origin/destination compatibility verification, two-step `git apply -` + `git add -N` (avoiding Git 2.43.0 `git apply --intent-to-add` index clobber), Windows SSH stdin forwarding, and `restoreSelection.HasSavedUncommittedEdits` ready for Slice 3.
- [ ] Milestone 3 (Slice 3): `PreflightResumeMissingDirectory` wire variant + TUI Resume wizard and Web Resume modal support (background directory validation, opt-in restore confirmation, stale-check cancellation, and Go/Web localization + web bundle build).

## Surprises & Discoveries

- Observation: Resume preflight currently has no universal missing-directory refusal.
  Evidence: `go/internal/daemon/server_runtime_preflight.go:79` (`runResumePreflightWithExecutor`) returns `PreflightResumeReady` immediately when `restoresNothing` is true, and for ordinary in-place attached resumes calls `PreflightResumeRepair` (`go/internal/controller/controller_resume.go:533`) which can return advisory readiness; the actual missing-directory refusal often happens only later inside `controller_resume_session.go:979-991` (`validateExistingProjectDirectory` + `resumeDirectoryMissing`) or `controller_resume_repair.go:1723,1948` (`missingCheckoutRestoreError` / `recoverMissingCheckout`). Because those refusals use generic `RefusalKindPrecondition` without a structured code or preflight variant, clients cannot distinguish a confirmed-missing attached directory from an unreachable host or permission error without fragile text matching.
- Observation: `checkpoint.applyWorkingState` is unsafe for an existing user directory.
  Evidence: `go/internal/checkpoint/snapshot.go:2395-2411` explicitly documents that `applyWorkingState` calls `git read-tree --reset -u`, which overwrites untracked collisions and assumes a fresh checkout. Existing `ExportCheckpointPatch` (`go/internal/controller/controller_checkpoint_export.go:295-355`) can also diff from an earlier base commit rather than uncommitted edits only. Therefore, Milestone 2 must materialize the selected verified recovery copy privately, derive tracked uncommitted diffs relative to the captured `HEAD`, check destination compatibility and conflict-freedom first, and apply patches without resetting, switching branches, or overwriting unrelated files.
- Observation: Attached sessions include both direct local/SSH directories and externally created Git linked worktrees, and Mjolnir does not record the main repository path for an externally attached worktree.
  Evidence: `go/internal/core/state.go:3234,5454-5467` (`State.Checkout` returns `CheckoutAttached{Path}` for directly attached sessions, distinct from managed workspaces/worktrees and borrowed children). Resume therefore cannot recreate a deleted attached worktree automatically and must ask the user for an existing directory on the same target.
- Observation: A non-existent path is distinct from a file at the path, a permission error, a Git error, or an unreachable SSH host (`#2416` follow-up `81fb16f18f`).
  Evidence: `controller_resume_session.go:2265` (`resumeDirectoryMissing`) uses `core.DirectoryPresent` locally and `workerstaging.DirectoryAvailable` over SSH to confirm absence; replacement directory eligibility must rely strictly on confirmed absence and recheck under admission.
- Observation: Post-connect `relay.InstallPromptContext` cannot guarantee delivery ahead of queued prompts on worker startup, AND conflating directory replacement with `WorkerLaunchConfig.ParkedMove` blocks consecutive directory rebinds after a mid-handoff crash.
  Evidence: Worker startup promotes queued commands during relay open before publishing the socket (`go/internal/worker/worker_runtime_unix.go:2078-2089`, `worker/relay.go:1457-1479`, `core/relay_dispatch_machine.go:104-139`), and `InstallPromptContext` rejects active prompts (`core/relay_dispatch_machine.go:1380-1385`). Initially reusing `WorkerLaunchConfig.ParkedMove` caused `preserveStartedMove` (`worker/launch_state.go`) to treat a started-but-unapplied directory notice as an exclusive unfinished Move, rejecting a subsequent directory replacement `C` after an interrupted `B`. Introducing a dedicated `core.ResumeDirectoryLaunch` (`OperationID`, `PromptContext`, `DiscardNative`) on `WorkerLaunchConfig`—with a separate `resume-directory:<opID>` marker and shared `installLaunchPromptContext` / `hasPendingStartupPrefix` helpers—delivers the notice during relay open ahead of queued prompts while keeping `ParkedMoveLaunch` and `worker/launch_state.go` strictly Move-exclusive.
- Observation: Retained attached directory replacement cannot safely publish the new path before stopping the old worker, nor safely roll back `NativeSessionID` after publication.
  Evidence: Publishing `B` while live worker `X` still runs in deleted `A` lets a failure or cancellation drop the intent and leave a fresh Resume reconnecting `X` in deleted `A`. Conversely, once `X` is stopped, `resume-parent-recovery.json` is staged for `B`, and `PublishSessionResumeRebind` commits `B` with cleared `NativeSessionID`, a failed start command can still mean `B`'s worker accepted launch (the same boundary `keepStartedResumeAfterFailure` enforces on the stopped route at `controller_resume_session.go:1908-1918`). Rolling back `NativeSessionID` after a possibly started boot would also cause a later rebind to discard the wrong conversation. Therefore, all directory-dependent validation, staging, and receipt writing run before `PublishSessionResumeRebind` (preserving `A` on any pre-publication failure), and after publication plain `mj resume` finishes recovery from `resume-parent-recovery.json`. Keeping a non-recursive two-slot `Previous` handoff on `CheckpointRestoreSpec` (plus `DiscardNative` on `ResumeDirectoryLaunch` when the retained worker rotated its native conversation while detached) ensures an interrupted consecutive rebind `A -> B -> C` never loses the discard invariant.
- Observation: Adding a new `PreflightResume` wire variant in Slice 1 before Slice 3 adds UI handlers would leave bundled Web/TUI clients unable to handle the new variant.
  Evidence: Existing clients decode `PreflightResumeReady`, `PreflightResumeConvertingRawCheckout`, and `PreflightResumeUnavailable`. Returning `PreflightResumeUnavailable` with the localized actionable CLI command in Slice 1 and Slice 2 keeps bundled clients compatible until Slice 3 introduces `PreflightResumeMissingDirectory` alongside the TUI and Web UI handlers.
- Observation: On Ubuntu 24.04's Git 2.43.0, `git apply --intent-to-add` writes a new index containing only the new intent-to-add entries, dropping all existing tracked and staged entries.
  Evidence: Reproduced twice during Slice 2 implementation (`git status` showed `D a, D b,  A c`). Slice 2 therefore applies edits in two steps—worktree-only `git apply -` followed by `git --literal-pathspecs add --intent-to-add --force --pathspec-from-file=- --pathspec-file-nul` for added paths—with a distinct non-refusal error naming `git add -N` if step 2 fails and state-based idempotent retry (`apply -R --check`).
- Observation: `git apply --check` alone does not verify that modified/deleted paths are tracked in the destination index (so an untracked/ignored file matching old bytes could be overwritten or deleted), and `git status -uno` hides `skip-worktree` and `assume-unchanged` entries while `git apply -R --check` treats executable-bit mismatches as warnings only.
  Evidence: All three reproduced on Git 2.43.0 during Slice 2 review. Slice 2 closes them by requiring `git apply --cached --check` (with `GIT_NO_LAZY_FETCH=1` + `GIT_ALLOW_PROTOCOL=none`), refusing sparse checkouts (`core.sparseCheckout=true`) and touched paths with `skip-worktree` (`S`) or `assume-unchanged` (lowercase) in `git ls-files -v -z`, and refusing saved edits that change an existing file's permissions (`ErrTrackedEditsModeChange`).
- Observation: `restoreSelection.HasSavedUncommittedEdits` is a metadata-level check (`checkpoint.SavedTrackedEdits`), so it can report true for a recovery copy whose full dry run later refuses (e.g. submodule/gitlink edit, mode change on an existing file, or cancelling edits yielding an empty patch).
  Evidence: Slice 2 audit (`controller/controller_resume_select.go`). Slice 3's preflight and UI should phrase the opt-in accurately (e.g. saved edits may be available; Resume verifies compatibility before applying and refuses without altering the directory on conflict or incompatibility).

## Decision Log

- Decision: Support picking another existing directory on the same target AND offer an opt-in choice to restore saved uncommitted tracked edits from the verified recovery copy, across CLI, TUI, and web.
  Rationale: Owner selected option `allow_new_dir_with_restore` on decision card `dec_b2805b69fa9dd6cc8624e57521f25118`.
  Date/Author: 2026-12-30 / owner (jbellis) via decision card.
- Decision: Deliver in three independently reviewable and pushable slices: (1) shared eligibility + transactional directory rebind + agent notice + CLI `--project-directory`, (2) safe opt-in uncommitted-edit restore (`--restore-uncommitted-edits`), (3) TUI and Web interactive UIs.
  Rationale: Keeps each diff small and reviewable, avoids dead half-wired flags between slices, and verifies backend durability and conflict safety before adding interactive UI state.
  Date/Author: 2026-12-30 / orchestrator.
- Decision: Default `RestoreUncommittedEdits` to `false` (explicit opt-in) and restrict directory replacement strictly to stopped or retained-repair directly attached sessions on bare targets whose original directory is confirmed absent.
  Rationale: Silently writing saved patches into an arbitrary user directory risks modifying unrelated work; restricting replacement to confirmed-missing attached checkouts keeps running sessions, parked wakes, borrowed children, automatic host replacement, and cross-target Moves cleanly unaffected.
  Date/Author: 2026-12-30 / orchestrator.
- Decision: Reuse `Controller.ResolveAndClassifyProjectDirectory` (the existing bare-target project directory validator used by New Session) rather than inventing a second validator, and never restore refs, branches, stashes, or `read-tree --reset -u` into the user-chosen directory.
  Rationale: One owner for target directory validation guarantees identical local bare, SSH POSIX, and SSH Windows rules; patch-only conflict-checked application guarantees we never clobber user files or rewrite branch state in an existing checkout.
  Date/Author: 2026-12-30 / orchestrator.
- Decision: Deliver directory-change context via dedicated `WorkerLaunchConfig.ResumeDirectory` (`core.ResumeDirectoryLaunch`), and split rollback vs roll-forward by route: stopped attached Resume rolls back via `RollbackFailedResume` before boot admission (keeping the binding once `resumeRuntimeHasBootOwner` / `keepStartedResumeAfterFailure`), while retained attached Resume stops any live worker, stages the replacement profile/handoff/receipt (preserving `Previous` in a two-slot `CheckpointRestoreSpec`) before `PublishSessionResumeRebind` (preserving the original directory on any pre-publication failure), and rolls forward via plain `mj resume` from `resume-parent-recovery.json` after publication. Defer the `PreflightResumeMissingDirectory` wire variant to Slice 3 so bundled Web/TUI clients keep receiving `PreflightResumeUnavailable` until UI handlers land.
  Rationale: Owner approved `stopped_plus_retained_handoff` (`dec_916c877f796f086622e4f21391561a20`) and approved separating directory replacement from `ParkedMoveLaunch` (`dec_1d363566c6a679086947fce7666e65b4`) so `worker/launch_state.go` remains strictly Move-exclusive and consecutive rebinds never collide with parked-Move launch fences.
  Date/Author: 2026-12-30 / owner (jbellis) & orchestrator.
- Decision: Apply saved tracked edits as a single combined `HEAD -> W` worktree patch (without preserving staging, disclosed in the agent notice) followed by separate `git add --intent-to-add --force` for newly added paths, immediately before `AcceptResumedSession` / `PublishSessionResumeRebind`; drop any in-process restore lock (accepting the same short check-to-write window already accepted for outside editors) and refuse saved edits that change an existing file's mode (`ErrTrackedEditsModeChange`).
  Rationale: Git 2.43.0's `git apply --intent-to-add` drops existing index entries; owner selected `drop_lock_refuse_modes` (`dec_4f3439d5719c7110f57d522067659706`) favoring simplicity over per-checkout/global/on-target lock machinery and scratch-tree mode rewriting.
  Date/Author: 2026-12-30 / owner (jbellis) via decision card.

## Outcomes & Retrospective

- **Milestone 1 (Slice 1) — Complete (`56439563ac`, reviewed HEAD `5ec2ec30c4`):** Landed shared missing-directory eligibility, transactional working-directory rebind for both stopped and retained attached sessions, dedicated `core.ResumeDirectoryLaunch` startup notice delivery, two-slot `Previous` handoff receipt durability, and CLI `--project-directory` support. Validated with 10,294/10,294 full non-race tests across all 13 touched packages, cross-OS test compilation, and check-only `l10ncheck`. Known accepted edge limit: a stopped session's plain retry after a crash before its first session opening may omit the advisory notice while preserving history and the replacement directory.
- **Milestone 2 (Slice 2) — Complete (`043a4b7a26`, reviewed/overridden HEAD `9507d60031`):** Landed `--restore-uncommitted-edits` across CLI, API, store, controller, checkpoint, and Windows SSH helper (`WindowsCheckoutGitWithInput`), deriving one `HEAD -> W` patch in a private bare repository on the daemon host with local object alternates and authenticated GitHub prerequisite fetches, applying immediately before `AcceptResumedSession` / `PublishSessionResumeRebind` via two-step `git apply -` + `git add -N`. Validated across all 10 touched packages (plus 30/30 Linux/Darwin/Windows `test -c`, check-only `l10ncheck`, and 44/44 post-merge focused tests). Scoped limits: SSH local-path origins refused with a dedicated message; legacy pre-origin-delta archives and originless attached repos save no edits; staging is not preserved (disclosed in the notice); concurrent outside/Mjolnir writes share the short check-to-write window (`drop_lock_refuse_modes`); existing-file mode changes are refused; identical pre-existing files at saved additions are adopted as intent-to-add without changing their mode; preflight saved-edit availability and interactive UIs are delivered in Milestone 3.
- **Milestone 3 (Slice 3):** Starting now.

## Context and Orientation

Mjolnir separates control plane (`go/internal/daemon` over `go/internal/controller` and `go/internal/store`) from data plane (`mj-worker` in `go/internal/worker`). An **attached session** is a session whose checkout is a user-managed directory on a bare target (`core.TargetTemplateLocalBare`, `core.TargetTemplateSshBare`, or a retained `core.TargetLocatorSshHostBare`), represented by `core.CheckoutAttached{Path}` from `StateState.Checkout(sessionID)` in `go/internal/core/state.go:5454`. By contrast, managed sessions use Mjolnir-owned clones/worktrees or container workspaces, and borrowed sub-agents share their parent's environment; neither is eligible for attached-directory replacement.

Key files participating in Resume today:

- `go/internal/core/state.go`: `SessionRecord.ProjectDirectory`, `StateState.Checkout`, `TargetLocator` union, and `ResumeRepositorySourcePreflight`.
- `go/internal/client/target.go`: `ResumeCompatibilityWithCheckout` and `ResumePlan` (`ResumePlanInPlace`, `ResumePlanRawToWorkspace`, `ResumePlanNeedsDaemonDecision`, etc.).
- `go/internal/client/daemon.go`: `ResumeSessionRequest` (daemon control wire request shared by CLI and TUI).
- `go/internal/server/server_api_types.go`, `server_api_sessions.go`, `server_actions.go`, `server_handlers.go`, `server_validation.go`: HTTP API `ResumeSessionRequest`, `ControllerActionResume`, and `PreflightResume` (`ready`, `converting-raw-checkout`, `unavailable`).
- `go/internal/daemon/server_runtime_preflight.go`, `server_runtime_run.go`, `server_runtime_api.go`, `daemon_resume.go`, `daemon_machine.go`: Resume preflight, HTTP-to-daemon action mapping, `startResumeSession`, `decideOrdinaryResume`, `ResumeSessionWithConfirmedLoss`, and `MachineValidateProjectDirectory`.
- `go/internal/store/database_sessions.go`: `SessionResumeOptions` and transactional session updates / `RollbackFailedResume`.
- `go/internal/controller/controller_worktree.go`: `ResolveAndClassifyProjectDirectory` (the canonical bare-target project directory validator across local bare, SSH POSIX, and SSH Windows via `workerstaging.NewProjectGit`) and `validateExistingProjectDirectory`.
- `go/internal/controller/controller_resume.go`, `controller_resume_session.go`, `controller_resume_repair.go`, `controller_resume_select.go`, `controller_resume_restore.go`: Resume observation, preflight, source selection (`selectRestoreSourceContext`, `verifiedRecoveryCopies`), missing-directory detection (`resumeDirectoryMissing`, `missingCheckoutRestoreError`, `recoverMissingCheckout`), transactional session reopen, and agent prompt context (`promptContexts` -> `relay.InstallPromptContext`).
- `go/internal/checkpoint/snapshot.go`, `archive_git.go`, `checkpoint_restore.go`, `mirror.go`: recovery-copy formats (published mirrors holding `WorkspaceSnapshot` with `WorkingState` tree/index/base, origin-delta archives, and legacy archives with staged/unstaged patches).
- `go/internal/cli/api_commands.go`, `dashboard_actions.go`, `dashboard_io.go`: `mj resume` CLI and TUI dashboard action plumbing.
- `go/internal/tui/wizards.go`, `wizards_dashboard_resume.go`, `lib.go`: `ResumeWizard`, `ProjectDirectoryCheck`, and `DashboardActionResumeSession`.
- `web/src/features/resume/SuspendedSessions.tsx`, `web/src/api/client.ts`, `web/src/api/types.ts`: Web Resume modal and API bindings.
- `go/internal/l10n/catalogs/{source,es,fr,pt-BR}.json` and `web/src/l10n/catalogs/{source,es,fr,pt-BR}.json`: localization catalogs (checked via check-only `(cd go/scripts/l10ncheck && go run . ../..)` and `web` tests; never run Go `l10ncheck -update`).

## Plan of Work

### Milestone 1 (Slice 1): Shared missing-directory eligibility, transactional rebind, agent notice, and CLI

Goal: A stopped (or retained-environment repair) directly attached session whose recorded working directory is confirmed absent can be resumed in another existing directory on the same bare target via the daemon API and `mj resume --project-directory <path>`, with structured missing-directory eligibility, safe transactional rebind/recovery boundaries, and guaranteed `ParkedMove` launch notice delivery.

1. Define ONE structured missing-directory eligibility check in `go/internal/controller/` (reusing `State.Checkout` to require `core.CheckoutAttached`, verifying in-place bare-target resume, confirming absence strictly via `resumeDirectoryMissing` / `DirectoryAvailable`, and excluding running sessions, parked wakes, borrowed children, automatic host replacements, and cross-target Moves). Keep `server.PreflightResume` wire-compatible in Slice 1 by returning `PreflightResumeUnavailable` with the localized actionable CLI command (deferring the `PreflightResumeMissingDirectory` tagged wire variant to Slice 3 alongside TUI and Web UI handlers). Never match refusal prose strings to detect eligibility.
2. Add optional `ProjectDirectory *string` to `server.ResumeSessionRequest`, `server.ControllerActionResume`, `client.ResumeSessionRequest`, and `store.SessionResumeOptions`. Wire decoding, validation, and forwarding across `server_api_types.go`, `server_api_sessions.go`, `server_actions.go`, `server_validation.go`, `daemon/server_runtime_run.go`, `daemon/daemon_resume.go`, and `controller/controller_resume_session.go`.
3. Under Resume admission (rechecking that the session is still a directly attached bare-target resume on the same target and that the recorded directory is still confirmed missing—refusing cleanly if the user passed `--project-directory` when the original directory still exists or for a non-attached/cross-target session), validate and canonicalize the chosen replacement directory via `Controller.ResolveAndClassifyProjectDirectory(targetID, chosenDir, executor)`. For retained `TargetLocatorSshHostBare` sessions, verify the configured target template still resolves to the same SSH host before accepting the directory.
4. Handle BOTH missing-directory resume paths through this shared rebind contract:
   - Ordinary stopped in-place attached Resume (`controller_resume_session.go`): instead of failing on the absent old path when a validated replacement path was supplied, rebind `ProjectDirectory`, derived `Project` source identity, and any target locator path fields transactionally in the Resume acceptance transaction, preserving the prior record so `RollbackFailedResume` restores the previous record cleanly if worker startup fails before a boot is admitted (while keeping the new binding once `resumeRuntimeHasBootOwner` / `keepStartedResumeAfterFailure` applies).
   - Retained-environment attached missing-checkout repair (`controller_resume_repair.go`): verify any unverifiable-copy refusal and durability requirement BEFORE preparing a swap, clearing queued prompts, or stopping a live worker. Then stop any live worker, stage the replacement profile, compacted handoff transcript, and durable `resume-parent-recovery.json` receipt (carrying `DiscardNativeSessionID` forward if a previous failed start left `NativeSessionID == nil`) BEFORE `PublishSessionResumeRebind` atomically updates `ProjectDirectory`/`Project`/placement and clears `NativeSessionID`. Any failure before publication leaves the original directory intact; after publication, a failed start rolls forward and plain `mj resume` finishes recovery from `resume-parent-recovery.json`.
5. Update the missing-directory refusal message (when no replacement directory was supplied) to remain actionable and name the CLI flag using `core.MjCommand("resume --session " + sessionID + " --project-directory <path>")`, keeping Go l10n catalogs in sync (checked with check-only `l10ncheck`).
6. Deliver the directory-change prompt-context note via `WorkerLaunchConfig.ParkedMove` (applied inside worker relay open before queued commands promote, covering both stopped native restore and retained handoff restart), telling the agent that its original working directory `<old>` was deleted and this session was resumed in `<new>`, and that uncommitted edits from the old directory were not restored (Slice 2 updates this note when edits are restored).
7. In `go/internal/cli/api_commands.go`, add `--project-directory <path>` to `mj resume`, pass it in `ResumeSessionRequest`, and print clear guidance if rejected for missing directory.

Proof of Milestone 1: Test-first repro fails on unchanged code (resuming a stopped or retained attached session with a deleted directory refuses with no way to specify another directory). After Slice 1, new tests in `go/internal/controller`, `go/internal/daemon`, and `go/cmd/mj/missing_checkout_unix_test.go` prove: (a) missing-directory eligibility triggers only when the attached directory is confirmed absent (not on file-at-path, permission error, or non-attached sessions) and preflight returns wire-compatible `PreflightResumeUnavailable` with actionable CLI guidance; (b) `mj resume --session <id> --project-directory <new>` succeeds on both stopped and retained attached sessions, updates persisted `ProjectDirectory` and `Project`, delivers the directory-change prompt context via `ParkedMove` ahead of queued prompts, and leaves a surviving session; (c) passing `--project-directory` when the original directory still exists or on a managed/cross-target session is refused, and unverifiable recovery copies refuse BEFORE stopping a live retained worker or clearing queued prompts; (d) a pre-boot failure on the stopped route rolls back the session record without touching the user's new directory, while a pre-publication failure on the retained route preserves the original directory and a post-publication start failure rolls forward cleanly on plain `mj resume` (and preserves `DiscardNativeSessionID` if the replacement directory is later deleted and rebound to a third directory).

### Milestone 2 (Slice 2): Safe opt-in restoration of saved uncommitted tracked edits

Goal: When the verified recovery copy of a missing attached session contains saved uncommitted tracked edits, preflight reports that availability, and a user who explicitly opts in (`--restore-uncommitted-edits` / `RestoreUncommittedEdits: true`) gets those tracked edits safely applied into the chosen directory—or a clean, zero-mutation refusal if the destination is incompatible or would conflict.

1. In `controller/controller_resume_select.go`, inspect the selected verified recovery copy (published mirror `GitPart` / `WorkspaceSnapshot.HasUncommittedState` / `!WorkingStateSkipped` or legacy archive non-empty staged/unstaged patches) to populate `HasSavedUncommittedEdits bool` on the structured `missing-directory` preflight result, bound to the exact selected recovery copy identity/generation so stale previews are invalidated if a recovery copy changes.
2. Add optional `RestoreUncommittedEdits bool` to `server.ResumeSessionRequest`, `server.ControllerActionResume`, `client.ResumeSessionRequest`, `store.SessionResumeOptions`, and CLI (`mj resume --restore-uncommitted-edits`). Refuse `RestoreUncommittedEdits: true` whenever `ProjectDirectory` is unset, when the selected verified copy has no saved uncommitted tracked edits (or working state was skipped), or when the destination is not a Git repository.
3. Implement ONE conflict-safe existing-directory tracked-edit applicator in `go/internal/checkpoint` + `go/internal/controller`:
   - Materialize the selected verified recovery copy in a private temporary scratch checkout on the daemon side (reusing `MaterializeScratchCheckout` / mirror `WorkspaceSnapshot` extraction, NEVER calling `applyWorkingState` or `git read-tree --reset -u` in the user's directory!).
   - Derive tracked uncommitted changes strictly relative to the snapshot's captured `HEAD` (both staged and unstaged tracked diffs, including file deletions and binary files—never including committed history ahead of an older base commit as `ExportCheckpointPatch` can). Ignore untracked files from the deleted checkout (the owner decision and issue `#2429` specifically scope this to saved uncommitted *tracked* edits).
   - Before touching a single byte in the user's chosen directory, validate the destination on the target (local bare, SSH bare POSIX, and SSH bare Windows via target command execution):
     - Destination is a valid Git checkout whose repository shares history / compatible origin or matching captured commit (or clearly check `git apply --check` against the destination's working tree and index).
     - Check whether applying the staged/unstaged diffs cleanly succeeds with `git apply --check` (and verify no staged/unstaged/untracked path collisions would be overwritten).
   - Never run `git reset`, `git checkout`, branch switches, ref updates, or stash mutations on the user's directory.
   - Apply patches atomically as far as Git allows: pre-check BOTH staged (`git apply --cached --check`) and working-tree (`git apply --check`) patches before applying either; if the second step unexpectedly fails after the first, roll back the staged index change (or apply as a single combined working-tree patch if that is cleaner and strictly atomic—verify staged vs working-tree preservation during Slice 2 design so no partial mutation survives!).
   - Crucially: run edit restoration BEFORE live sync replaces the old recovery copy! If restoration is refused (conflict, different repo, non-git dir, SSH transfer error), fail Resume cleanly with a clear refusal telling the user nothing in `<new-dir>` was changed and they can still resume there without `--restore-uncommitted-edits` while keeping the old recovery copy intact!
4. Update the agent startup prompt context from Milestone 1 to state accurately when saved uncommitted tracked edits were restored into `<new>` (versus not restored).
5. Ensure rollback safety: if worker launch fails *after* edits were applied (or if the user retries Resume), handle cleanly without deleting user files or re-applying edits twice (verify idempotence / refusal if edits are already present!).

Proof of Milestone 2: Automated tests in `go/internal/checkpoint`, `go/internal/controller`, `go/internal/daemon`, and `go/cmd/mj/missing_checkout_unix_test.go` prove: (a) staged-only, unstaged-only, staged+unstaged, file deletions, and binary file edits all restore accurately into a clean replacement checkout of the same repo; (b) preflight accurately reports `HasSavedUncommittedEdits` true vs false (including when `WorkingStateSkipped` is true or recovery copy is plain-directory/clean); (c) incompatible destination (plain folder, unrelated Git repo, conflicting local edit, untracked file collision) refuses cleanly with zero files altered in the destination and preserves the recovery copy so retrying without `--restore-uncommitted-edits` succeeds; (d) agent prompt context reflects whether edits were restored; (e) cross-OS `GOOS=linux|darwin|windows` test compilation passes.

### Milestone 3 (Slice 3): TUI Resume wizard and Web Resume modal

Goal: Users in both the terminal dashboard and the web viewer get a smooth, non-blocking interactive flow whenever Resume preflight reports a missing attached working directory.

1. **TUI (`go/internal/tui/wizards.go`, `wizards_dashboard_resume.go`, `lib.go`, `go/internal/cli/dashboard_actions.go`, `dashboard_io.go`):**
   - When Resume preflight returns `PreflightResumeMissingDirectory`, transition the Resume wizard to a replacement-directory step showing the missing path and target, with a directory input field validated asynchronously via `ProjectDirectoryCheck` / `MachineValidateProjectDirectory` (never blocking the TUI render loop, using generation numbers to discard stale async replies).
   - When `HasSavedUncommittedEdits` is true, present an explicit opt-in toggle/checkbox (default unchecked) to restore saved uncommitted tracked edits into the chosen directory, with concise guidance that Resume will refuse without modifying the directory if edits conflict.
   - Pass the chosen `ProjectDirectory` and `RestoreUncommittedEdits` through `DashboardActionResumeSession` into `client.ResumeSessionRequest`. Keep transcript preview (`dashboard_io.go:2386`) and Move review completely distinct and untouched.
2. **Web (`web/src/features/resume/SuspendedSessions.tsx`, `web/src/api/client.ts`, `web/src/api/types.ts`):**
   - Decode the new `missing-directory` preflight variant in `web/src/api/types.ts` and `client.ts`.
   - In `SuspendedSessions.tsx`, when preflight returns `missing-directory`, render a directory input (validated asynchronously via the existing directory-validation API, aborting/cancelling stale checks on input or target change) and, when `has_saved_uncommitted_edits` is true, an opt-in checkbox (default unchecked) before enabling the Resume button.
   - Pass `project_directory` and `restore_uncommitted_edits` in `dispatchAction`.
3. **Localization & Accessibility:**
   - Add all new user-facing strings to Go (`go/internal/l10n/catalogs/{source,es,fr,pt-BR}.json`) and Web (`web/src/l10n/catalogs/{source,es,fr,pt-BR}.json`) catalogs. Verify with check-only `(cd go/scripts/l10ncheck && go run . ../..)` and `web` l10n/unit tests and production web bundle build (`web/` builds into `go/internal/server/data/web/dist`).

Proof of Milestone 3: TUI wizard tests (including golden/render tests and async generation cancellation tests), Web component tests (`SuspendedSessions` rendering the missing-directory form, async validation, opt-in restore checkbox, stale-request cancellation, and payload dispatch), check-only Go `l10ncheck`, and `web` build/test suite all pass cleanly with zero blocking I/O on UI loops.

## Concrete Steps

All commands run from the repository root unless noted otherwise, using a clean UTC environment (`env -u BASH_ENV -u GIT_CONFIG_COUNT -u GIT_CONFIG_PARAMETERS GIT_CONFIG_GLOBAL=/dev/null TZ=UTC`) with any `harness-git-*` entries removed from `PATH`:

    # Static & compile checks
    gofmt -l go/internal/...
    go/scripts/go-dev build ./...
    go/scripts/go-dev vet ./...
    (cd go/scripts/l10ncheck && go run . ../..)

    # Cross-OS compilation checks for touched packages (remove generated binaries immediately)
    GOOS=linux GOARCH=amd64 go/scripts/go-dev test -c -o /dev/null ./internal/controller
    GOOS=darwin GOARCH=amd64 go/scripts/go-dev test -c -o /dev/null ./internal/controller
    GOOS=windows GOARCH=amd64 go/scripts/go-dev test -c -o /dev/null ./internal/controller

    # Focused tests per slice (plain and -race with CGO_ENABLED=1)
    go/scripts/go-dev test -count=1 -v -run '<focused-filter>' ./internal/controller ./internal/daemon ./cmd/mj

    # Web validation (Milestone 3)
    (cd web && npm test && npm run build)

## Validation and Acceptance

Acceptance is met when all three milestones pass before-push review, full non-race package test suites for every touched package, cross-OS compilation checks, check-only `l10ncheck`, and web tests/build, and demonstrate the following observable behaviors:

1. Deleting the working directory of a stopped or retained attached session causes Resume preflight to report `missing-directory` (only when absence is confirmed, never on permission/SSH errors or non-attached sessions).
2. `mj resume --session <id> --project-directory <new-dir>` (and the TUI and Web Resume flows) validates `<new-dir>` via the bare-target validator, rebinds the session cleanly, resumes the worker in `<new-dir>`, and delivers a prompt context informing the agent that its working directory changed from `<old>` to `<new>`.
3. With `--restore-uncommitted-edits` (or the UI opt-in checkbox), saved uncommitted tracked edits from the verified recovery copy are applied into a compatible `<new-dir>`, while any conflict or incompatible destination refuses cleanly without modifying `<new-dir>` and without discarding the recovery copy so the user can retry without restoring edits.

## Idempotence and Recovery

Every milestone is additive and safe to retry:

- If directory validation fails before admission, nothing in SQLite or on the target changes.
- If uncommitted-edit application fails pre-check or errors, nothing in the chosen directory is altered and the prior recovery copy remains intact until Resume succeeds without restoring edits (or succeeds with them).
- If worker launch fails before a boot is admitted on the stopped route, `RollbackFailedResume` restores the session's prior record without deleting any files in the user's chosen directory; once a boot is admitted (`keepStartedResumeAfterFailure`), the new binding stays so an unacknowledged running boot is not orphaned.
- On the retained attached route, any failure before `PublishSessionResumeRebind` (including directory validation, unverifiable-copy refusal, worker stop, staging, or receipt write) leaves the original directory recorded; once publication commits after the old worker stops and `resume-parent-recovery.json` is durable, a failed start rolls forward and plain `mj resume` finishes recovery in the replacement directory without modifying or deleting user files.
- Work on each milestone happens in an isolated detached worktree until audited, reviewed, and merged cleanly onto `master`.

## Artifacts and Notes

- Reconnaissance report: `.mj/agents/1f3149b0cec4b279184b885fc7feccd7/recon.md` (local session report directory).
- Related commits from `#2416` for reference in git history: `6822bc76b1`, `f164a26b25`, `4055f4ea76`, `81fb16f18f`, `81604aa7e2`.

## Interfaces and Dependencies

Key shared types and boundaries across the three milestones (exact field names to be verified and refined during Slice 1 and Slice 2 implementation while preserving wire backward compatibility):

In `go/internal/server/server_actions.go` (tagged JSON `"kind": "missing-directory"`):

    type PreflightResumeMissingDirectory struct {
        OriginalDirectory       string `json:"original_directory"`
        TargetID                string `json:"target_id"`
        HasSavedUncommittedEdits bool   `json:"has_saved_uncommitted_edits,omitempty"` // added in Milestone 2
    }

In `go/internal/server/server_api_types.go`, `go/internal/client/daemon.go`, and `go/internal/store/database_sessions.go`:

    // Optional fields added to ResumeSessionRequest / ControllerActionResume / SessionResumeOptions:
    ProjectDirectory        *string `json:"project_directory,omitempty"`        // Milestone 1
    RestoreUncommittedEdits bool    `json:"restore_uncommitted_edits,omitempty"` // Milestone 2

Directory validation reuses `Controller.ResolveAndClassifyProjectDirectory` (`go/internal/controller/controller_worktree.go:223`) and `daemon.MachineValidateProjectDirectory` (`go/internal/daemon/daemon_machine.go:69`). Agent notification reuses `promptContexts` and `relay.InstallPromptContext` (`go/internal/controller/controller_resume_restore.go:761-807`).
