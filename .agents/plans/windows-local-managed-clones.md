# Managed clones for sessions on a Windows controller

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It resolves GitHub issue #1292 (a Windows controller runs POSIX tools and requires POSIX paths for local managed checkouts) and the local half of GitHub issue #1791 (managed clones on a Windows host). The SSH half of #1791 stays open; see the Decision Log.


## Purpose / Big Picture

Mjolnir's daemon (the "controller", started by `mj daemon-run`) runs on the user's computer and starts sessions. Each session has a worker process (`mj-worker`, staged as `hel.exe` on Windows) that runs a coding agent such as Claude Code or Codex. By default on Linux and macOS the daemon gives each session its own "managed clone": an independent Git clone of the user's repository, created under `<repository>\.mj\clones\<session-id>`, so the agent edits an isolated copy and the user's checkout is untouched. A "managed worktree" is the older form of the same idea, a linked Git worktree under `.mj/worktrees/<session-id>`; new sessions get clones, and the worktree form survives only in old stored sessions.

On Windows, a session that runs on the user's own computer (`mj new --target localhost`, which this repository supports since commit 730471ac7) cannot have a managed clone. It runs directly in the checkout the user selected, so an agent's edits land in the user's working copy, and the options `create_managed_worktree`, `branch` and `base` are refused with the text "a managed clone is not yet supported on Windows targets (#1791)". The reason is that the code which creates, restores and removes managed checkouts runs POSIX programs (`mkdir`, `mv`, `rm`, `cp`, `test`, `sh`) on the controller and checks paths with POSIX rules, so a `C:\...` path is rejected. A Windows controller that runs a session in a Docker container has the same defect, because the container's checkout also lives on the controller; 46 controller tests skip on Windows with the message "#1292: a local managed checkout runs mkdir and requires POSIX paths".

After this plan, a Windows user can run `mj simple` in a Git repository (it always asks for a managed clone on the `localhost` target, `go/internal/cli/simple.go` line 90) or create a session on `localhost` with the daemon option `create_managed_worktree` set (the API field in `go/internal/client/daemon.go`; find how `mj new --help` and `mj api` spell it) and get a session whose worker and agent run inside `C:\src\app\.mj\clones\<session-id>`. The user's own checkout stays untouched while the agent works. `mj destroy` removes the clone, and the branch rules that already exist for Unix (keep a branch with unmerged commits, delete one that is merged) apply unchanged. A Windows controller that runs container sessions can create, checkpoint, restore and retire managed checkouts too, and the 46 skipped tests run and pass on Windows.

To see it working: on a Windows computer with Git for Windows installed, build `go/bin/mj` and `go/bin/mj-worker` (`go/scripts/build.sh`), use an isolated instance (any `mj --instance clone-test ...` command starts that instance's own daemon), create the session above in a Git repository, confirm that `git -C C:\src\app\.mj\clones\<session-id> status` works and that a file the agent writes appears only in the clone, then `mj --instance clone-test destroy <session>` and confirm the clone directory is gone.


## Progress

- [x] (2026-12-15 11:35Z) Research and plan written by the parent session from reading `controller_worktree.go`, `targets_managed_target.go`, `core/state.go` and the two issues. No code changed.
- [ ] Milestone 1: host path rules for managed checkouts (`ManagedWorktree.validate` and friends accept `C:\...` for a local target, and git's `C:/...` output is normalised in one place).
- [ ] Milestone 2: one owner for the file operations a managed checkout needs (`mkdir`, rename, copy, remove tree, remove empty directory) in `go/internal/targets`, done in Go for a local target and unchanged `sh` and POSIX tools for an SSH target; replace the call sites in `controller_worktree.go`.
- [ ] Milestone 3: lift the 46 `#1292` skips on Windows and fix what they find. Closes #1292.
- [ ] Milestone 4: a local Windows session (and only a local one) may create a managed clone: lift the #1791 refusals for a local Windows template, offer the option, reword the session notice (all catalogs).
- [ ] Milestone 5: end-to-end proof on a real Windows computer and in the Windows CI lane, flip the default to match Unix, narrow issue #1791 to SSH Windows hosts, update docs.


## Surprises & Discoveries

- Observation: `mj simple` (`go/internal/cli/simple.go`, lines 85 to 96) requires the `localhost` target and always sets `CreateManagedWorktree` to true, while `RequireManagedCloneTarget` refuses every Windows template. By reading alone, `mj simple` therefore appears to fail on a Windows controller today with the #1791 refusal, which `AGENTS.md` calls a dead end ("never leave the user stuck"). Not yet run; the implementer should run it first on Windows and record the exact output here. Milestone 4 removes the refusal for a local Windows template, which fixes `mj simple` as a side effect; Milestone 4's validation includes running it.
  Evidence: code reading on 2026-12-15, no run.

(Record further surprises here with evidence such as a test failure line. The risks the author expects are listed in `Context and Orientation`, "Windows behaviour that will bite".)


## Decision Log

- Decision: scope is the controller's own machine only. A managed checkout whose target is `core.ManagedWorktreeTargetLocal` (a local Windows session, and a container session's checkout on a Windows controller) is in scope; a Windows host reached over SSH (`core.ManagedWorktreeTargetSsh` to a Windows machine) is not, and keeps its refusal.
  Rationale: the controller can do filesystem work in Go (`os`, `filepath`) on its own machine, which is the no-PowerShell, no-`cmd.exe` rule the owner set for Windows (`.agents/plans/windows-target-commands-without-powershell.md`). Doing the same on a remote Windows host needs a new `hel.exe worker ...` subcommand and a protocol, a separate design. One slice that the owner can use today (the user's own PC) is worth shipping first.
  Date/Author: 2026-12-15, parent session.

- Decision: add file-operation helpers beside `PathExistsOnManagedTarget` in `go/internal/targets/targets_managed_target.go` that switch on the target kind, rather than adding `runtime.GOOS` checks at each of the roughly 20 call sites.
  Rationale: that function already answers "does this path exist" with `os.Stat` for a local target and `test -e` over SSH. One owner per fact: each operation has exactly one place that knows how to do it per target kind, and the controller code asks it. This is dispatch on target kind, not a fallback; on a local target the POSIX program is never run, on any operating system.
  Date/Author: 2026-12-15, parent session.

- Decision: a local target does the work in Go on every operating system, including Linux and macOS, not only on Windows.
  Rationale: two paths for one job (processes on Unix, Go on Windows) is the shape the plan is removing. The Unix behaviour that must survive is the one `removeManagedWorktreeCheckoutRemoveClone` encodes (make owner-read-only directories writable before deleting); Milestone 2 reproduces it in Go and keeps the tests that cover it.
  Date/Author: 2026-12-15, parent session.

- Decision: the default for a local Windows session changes to match Unix (a managed clone when the project is a primary checkout) only in the last milestone, after the end-to-end proof.
  Rationale: the user asked for worktree support, and one default per behaviour is simpler than a Windows exception. A cloning default is slow on a very large repository, so it ships last and is one line to revert.
  Date/Author: 2026-12-15, parent session.

- Decision: no new Windows-only unit tests of the helpers. Lifting the 46 existing skipped tests, extending the existing Windows end-to-end test, and a few tests of tricky conditions (read-only files, a held file, drive-letter case, long paths) are the proof.
  Rationale: `AGENTS.md`, "Which tests to add".
  Date/Author: 2026-12-15, parent session.


## Outcomes & Retrospective

(To be written at each milestone and at completion.)


## Context and Orientation

Read `AGENTS.md` at the repository root first. The rules that matter here: commit each validated milestone to the current branch and push to `origin/master` (`git push origin HEAD:master`; when rejected, `git fetch` and `git merge origin/master`, never rebase); stage only files you changed; run every `go test` outside any restricted sandbox; test a built `mj` only in a named instance (`mj --instance <name> ...`, and stop its daemon with `mj --instance <name> daemon stop` when done); a development build refuses to touch the default instance; session shells export `MJ_CONFIG_DIR` and `MJ_DATA_DIR` which override `--instance`, so run instance commands with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID` in front. Claim the work first: assign yourself to #1292 (already assigned to the owner) and #1791 and add the `agent-in-progress` label; remove the label if you stand down.

Terms. The "controller" or "daemon" is the long-running `mj daemon-run` process; the Go code that decides what to do for a session is `go/internal/controller`. A "target" is where a session's worker runs: a Docker container, an SSH machine, or the controller's own machine ("local bare", `core.TargetTemplateLocalBare`, whose default instance is called `localhost`). A "managed checkout" is a clone (or old-style linked worktree) the daemon makes for one session; its record is `core.ManagedWorktree` in `go/internal/core/state.go` (fields `SourceProjectDirectory`, `SourceRepository`, `WorktreeRoot`, `Branch`, `Target`, `BaseCommit`, `Kind`). `ManagedWorktree.Target` is a `core.ManagedWorktreeTarget`, either `ManagedWorktreeTargetLocal{}` (the checkout is on the controller's machine) or `ManagedWorktreeTargetSsh{...}` (it is on an SSH machine). A "command executor" (`core.CommandExecutor`) runs a `core.CommandSpec` (a program and arguments) and returns its output.

How the code works today. `go/internal/controller/controller_worktree.go` (about 4400 lines) holds all managed-checkout logic. It builds commands with `targets.ManagedTargetCommand(class, target, program, args)` (`go/internal/targets/targets_managed_target.go`), which for a local target returns a plain `core.NewCommandSpec(program, args)`, meaning the executor starts that program on the controller; for an SSH target it wraps the command in `ssh`. Git commands go through `managedGitCommand` / `managedGitStdout` and are fine on Windows when Git for Windows is on `PATH` (the daemon already requires Git on a Windows controller). The non-Git programs are the problem. As of the commit this plan was written at, they are (line numbers drift; search for the program name): `mkdir -p` at lines about 2636 (`createManagedWorktree`), 2855 (`createManagedCloneWithSnapshot`), 3468 and 3749; `mv` at about 3032 and 3625 (publishing a staged clone to its final path); `rm` at about 3060 and 3659 (discarding a staging clone); `cp` at about 3306 (`copyCloneLocalGitPreferences`, copying the source repository's `.git/info/exclude`); `sh -c` with `removeManagedWorktreeCheckoutRemoveClone` at about 4000 (`removeManagedWorktreeCheckout`, which runs `find ... chmod u+w` then `rm -rf`) and with a script at about 4157 (`removeMissingLinkedWorktreeAdmin`, old linked worktrees); `rmdir` at about 4385 (`removeEmptyManagedWorktreeDirectories`, whose Go branch for a local target already exists and uses `isDirectoryNotEmpty`, which has a Windows implementation in `controller_worktree_windows.go`); `test -d` at about 207 (`validateExistingProjectDirectory`); and two `env` uses at about 609 and 1028 that you must read before deciding (they may only wrap `git`). Some of these are inside branches that run only for an SSH target (the `sh` at about 2249 and about 476 is SSH-only; `ensureManagedWorktreeExcluded` already has a Go branch for a local target); do not touch SSH-only branches except to leave them behaving exactly as now.

Path rules. `core.IsAbsolute` in `go/internal/core/target_path.go` answers "does this path start at the POSIX root of its target"; on a Windows controller it returns false for `C:\x` on purpose, because it is for target paths. `ManagedWorktree.validate` (`go/internal/core/state.go`, about line 2278) uses it for all three paths, so a Windows controller's local checkout fails validation with "managed worktree source project directory must be an absolute safe path". A local bare session's own paths already use host rules instead: see `localBareProjectPathIsSafe` and `ValidateLocalBareProjectPath` in `go/internal/core/session_host.go` (`filepath.IsAbs` and no `..`). The existing helpers for target paths are in `go/internal/core/target_path.go` (`IsAbsoluteForSSH`, `JoinForSSH`, `HostPathParent`, `HostPathKey` for comparing host paths, `Join`, `Normalize`). Rule from `AGENTS.md`: use `path/filepath` for a path on this machine and the helpers in `target_path.go` for a path on a target; search for an existing helper before writing one.

What a local Windows session is. `.agents/plans/windows-local-sessions.md` (checked in, now mostly complete) made the controller's own machine a Windows target: `targets.WindowsTargetOf(locator)` in `go/internal/targets/targets_windows_target.go` returns a `WindowsTarget`, and `.Local()` is true when that Windows host is the controller itself; `TargetTemplate.HostOS().IsWindows()` is the question the refusals ask. The end-to-end test `TestALocalWindowsSessionAnswersSurvivesADaemonRestartAndLeavesNothingWhenDestroyed` in `go/cmd/mj/local_session_test.go` creates, prompts, restarts the daemon, prompts again, destroys, and checks nothing is left; it builds a stamped worker and runs the test binary itself as a stand-in harness. Cleanup of a local Windows session root retries `os.RemoveAll` only while Windows says another process holds a file: `removeLocalWindowsTree` in `go/internal/targets/targets_windows_local_cleanup.go`, bounded by `WindowsCleanupAttempts` and `WindowsCleanupRetryMs` (a bound that plan reused from the SSH cleanup, not measured).

The refusals to lift in Milestone 4, all in `go/internal/controller`: `RequireManagedCloneTarget` (`controller.go`, about line 897) refuses every Windows template; the check near line 1291 refuses `branch` and `base` for a Windows template; `ManagedWorktreeOptions` (`controller_worktree.go`, line 128) returns "not available" for a Windows template; `directCheckoutNotice` (`controller_worktree.go`, line 34) tells the user the session "runs directly in the selected checkout". `EnsureSupportedOnWindowsTarget` (`controller.go`, about line 917) is a separate gate for Move, Resume across operating systems, orchestrators and suspend; it is not changed by this plan.

Windows behaviour that will bite (the author's expectations, not yet proven; Milestone 1 and 2 prove or disprove each, and every finding goes in `Surprises & Discoveries`). First, Git writes pack and object files read-only; Go's `os.Remove` on Windows clears the read-only attribute before retrying a delete, which is why `os.RemoveAll` should delete a clone, but prove it with a clone that really has packed objects. Second, Windows will not delete or rename a file or directory another process has open, including the agent's own child processes, antivirus and the search indexer; the destroy path must stop the worker first (`AGENTS.md`: terminate the owning process, then remove files) and use the existing held-by-another-process retry, not a new loop. Third, `git rev-parse --show-toplevel` and similar commands print `C:/src/app`; `gitOutputPath` (`controller_worktree.go`, line 988) calls `core.CanonicalGitOutputPath` for a local target, and that is the one place to normalise to the host spelling. Fourth, Windows paths compare case-insensitively (`C:\Src` equals `c:\src`), so the "is the project directory inside its repository" and "does the worktree root match the session-owned path" checks must compare with `core.HostPathKey` or equivalent, not byte equality. Fifth, `MAX_PATH` of 260 characters: a clone path is `<repo>\.mj\clones\<36-character session id>\<repo-relative path>`; Go's `os` adds the `\\?\` prefix itself but Git for Windows needs `core.longpaths=true`; test with a deep tree and, if it fails, set the option for the clone's `git clone` and record the decision. Sixth, `os.Rename` of a staged clone directory onto its final name fails if anything holds a handle inside the staged tree; the staging directory is created by this same function a moment earlier, so a failure there is a real error to report, not to retry blindly. Seventh, `core.autocrlf` is true by default in Git for Windows, so a clone's working tree uses CRLF where the source repository's checkout does; `controller_checkpoint_export.go` (about line 188) already reasons about this for export. Do not change that behaviour; make sure no test of yours depends on line endings.


## Plan of Work

### Milestone 1: host path rules for managed checkouts

Goal: a `ManagedWorktree` whose `Target` is local validates and computes paths with the controller's own path rules, so a Windows checkout record is valid. At the end, a Go test on Windows can build a `core.ManagedWorktree` for `C:\Users\x\repo` with a drive letter, a UNC path and a mixed-case drive, have it validate, round-trip through the store JSON, and give the right `CheckoutDirectory()`; the same test for a POSIX path still passes on Linux and macOS, and an SSH-target record still validates by POSIX rules.

Work. In `go/internal/core/state.go`, change `ManagedWorktree.validate` so the absolute-and-safe check and the expected-root comparison use host path rules when `w.Target` is `ManagedWorktreeTargetLocal` and POSIX target rules (as now) when it is `ManagedWorktreeTargetSsh`. Reuse `localBareProjectPathIsSafe`-style logic (`filepath.IsAbs` and no `..`) rather than writing a second predicate; if two predicates for "is this a safe absolute path on this machine" end up existing, merge them into one in `session_host.go` and use it from both. Make the prefix test `statePathStripPrefix`, the components comparison (`statePathComponents`) and `CheckoutDirectory` compare drive letters and directory names case-insensitively on Windows only, using the existing host-path comparison helpers in `target_path.go`. Check `go/internal/client/target.go:27` and the places that build `ManagedWorktreeTargetLocal{}` (`controller_checkpoint_export.go:485`, `controller_worktree.go` about lines 1506, 1712, 2177) for any POSIX assumption. Make `gitOutputPath` return the host spelling of Git's output for a local target and confirm `core.CanonicalGitOutputPath` already does so on Windows; fix it there if not.

Validation. From the `go/` directory on a Windows computer: `go/scripts/go-dev test ./internal/core -run ManagedWorktree -count=1` and the same on Linux (CI or a container) to prove nothing moved there. Extend the existing table test that covers `ManagedWorktree` validation rather than adding a new family; if there is none, add a single golden-style table test in `go/internal/core` named `TestAManagedCheckoutOnTheControllersMachineUsesItsOwnPathRules`. Run `go/scripts/go-dev vet ./internal/core`.

### Milestone 2: one owner for managed-checkout file operations

Goal: nothing in `controller_worktree.go` starts `mkdir`, `mv`, `rm`, `cp`, `rmdir`, `test` or `sh` for a local target. At the end, creating, publishing, discarding and removing a managed clone on a local target is done by Go code, on every operating system, and the same operations for an SSH target run the same POSIX commands as before.

Work. In `go/internal/targets/targets_managed_target.go`, next to `PathExistsOnManagedTarget`, add functions with these shapes (names are prescriptive so that the next reader finds them): `MakeDirectoryOnManagedTarget(executor, target, path)` (create a directory and its parents), `RenameOnManagedTarget(executor, target, from, to)` (publish a staged clone), `CopyFileOnManagedTarget(executor, target, from, to)` (the exclude file copy), `RemoveTreeOnManagedTarget(executor, target, path)` (discard staging and retire a clone), and `RemoveEmptyDirectoriesOnManagedTarget(executor, target, paths...)`. Each does the file operation with `os` for a local target and runs the program the controller runs today (`mkdir -p`, `mv`, `cp`, the `find`/`chmod`/`rm -rf` script, `rmdir`) through `ExecuteChecked` for an SSH target, with the same purpose strings so existing log and golden output do not change. `RemoveTreeOnManagedTarget` for a local target must first, on Unix only, walk the tree without following symlinks and add the owner-write bit to directories the current user owns that lack it (what `removeManagedWorktreeCheckoutRemoveClone` does with `find -P ... ! -perm -0200 -exec chmod u+w`), then remove the tree; on Windows it removes with the held-by-another-process retry in `removeLocalWindowsTree` (move that function and its two bound constants to a file that is not Windows-only if needed, or export it; do not copy it). Then replace each call site in `controller_worktree.go` listed under `Context and Orientation`. Replace the local `test -d` with `os.Stat` (or an existing helper) and read the two `env` uses first. Leave the SSH-only branches and the old linked-worktree branch (`removeMissingLinkedWorktreeAdmin`) as they are unless they run for a local target, in which case port them the same way; if the legacy linked-worktree restore cannot be reached on Windows (no Windows controller ever had such a record, because a Windows controller never ran local sessions before), say so in the Decision Log and make the Windows build refuse it with a clear message rather than carry the code.

Validation. On Linux, from `go/`: `go/scripts/go-dev test ./internal/controller -run 'Worktree|Clone|Archiv|ForceDestroy|VerifiedClose|FailedResume' -count=1` and `go/scripts/go-dev test ./internal/targets -count=1`; the Unix behaviour must not change, including the case of a clone containing an owner-read-only directory (if no existing test covers it, add one tricky-condition test in `go/internal/targets` named `TestRemovingAClonePrunesOwnerReadOnlyDirectories`). On Windows, add one test, `TestRemovingAClonePrunesReadOnlyGitObjectsAndWaitsForAHeldFile`, that builds a real clone with `git clone`, `git gc` so objects are packed and read-only, holds a file open from the test, starts the removal, closes the file after a short delay, and expects the removal to succeed; it fails if the retry is missing.

### Milestone 3: lift the `#1292` skips

Goal: the 46 controller tests that skip on Windows with "#1292: a local managed checkout runs mkdir and requires POSIX paths" run and pass on a Windows computer and in the Windows CI lane. At the end, `grep -rn "#1292" go` finds no skip.

Work. The skips are `lifecycleAIgnoredOnWindows(t, "#1292: ...")` calls and `t.Skip("#1292: ...")` calls in `go/internal/controller/controller_lifecycle_tests_a1_test.go`, `..._a2_test.go`, `controller_publication_test.go`, `controller_resume_tests_conversion_test.go`, `controller_resume_tests_failed_test.go`, `controller_worktree_tests_d_test.go` and any other file `grep -rn "#1292" go` finds; the issue body (`gh issue view 1292`) lists the test names. Delete each skip line, run the test on Windows, and fix what it finds. Expect fixture problems (POSIX temp paths, `file://` URLs, `/bin/sh` hook scripts, CRLF in expected output) separately from product problems (the earlier milestones). Fix a fixture in the test; fix a product bug in the product and note it in `Surprises & Discoveries`. Do not re-skip a test for a reason you did not file as a new issue with its own number. A test whose subject is a Unix-only mechanism (for example a POSIX permission mode) may skip on Windows, but only under the name of that mechanism and with a new issue if the product behaviour is missing.

Validation. On Windows from `go/`: `go/scripts/go-dev test ./internal/controller -run '<the names in the issue, joined with |>' -count=1` and confirm the output lists them as `PASS`, not `SKIP` (use `-v` and `grep -c "^--- SKIP"`; Go also prints `[no tests to run]` and exits zero on an empty match, so confirm the count). Then run the package whole once on Windows: `go/scripts/go-dev test ./internal/controller -count=1`. Commit and push this milestone alone; it closes #1292, so reference it in the commit body.

### Milestone 4: a local Windows session may create a managed clone

Goal: `mj new --target localhost` on Windows accepts the managed-clone options and runs the session in the clone. At the end, an isolated daemon on Windows creates a session with a clone under `<repo>\.mj\clones\<id>`, the worker's working directory is that clone, and `branch` and `base` choose its starting revision as on Unix.

Work. Decide, in one function, whether a template can have a managed clone: a template can unless it is a Windows host reached over SSH. Use the existing owner of "which Windows host" (`targets.WindowsTargetOf` for a locator; for a template, ask whether it is `core.TargetTemplateLocalBare` and the controller is Windows, or whether the template's SSH connection names Windows; find the existing template-level predicate behind `TargetTemplate.HostOS()` and extend it with the "is this the controller's own machine" fact instead of adding a second predicate). Use that function in `RequireManagedCloneTarget`, in the `branch`/`base` refusal near `controller.go:1291`, and in `ManagedWorktreeOptions` so it inspects the project (as the Unix path does with `inspectRawProject`; confirm it runs on Windows, since the POSIX inspection "could not run there" according to the comment at `controller_worktree.go:128`). Reword the refusals so they say a Windows host reached over SSH cannot have a managed clone yet (#1791) and that the user can omit `create_managed_worktree` to run in the selected checkout. Find where the worker's project directory is chosen for a local bare session with a managed checkout on Unix (search for `CheckoutDirectory()` callers and the local bare locator's `ProjectDirectory`), and make sure a Windows local session uses the same code, so the worker's launch configuration names the clone. Update `directCheckoutNotice` so a local Windows session that has a clone no longer says it runs directly in the selected checkout, keeping the true remainder (the Git sandbox and `gh` approval rules are not yet available); it must remain a `l10n` message. Add the new text to every catalog: run `go -C go/scripts/l10ncheck run . -update ../..` from the repository root, fill the empty entries in every language following `.agents/docs/translation-glossary.md`, and run it again until it reports nothing empty; CI fails on any empty entry. Update the pseudo-language golden if `TestDashboardInPseudoLanguageGolden` changes (regenerate with `TZ=UTC MJ_UPDATE_GOLDEN=1` and read the diff).

Validation. On Windows, extend the existing end-to-end test `TestALocalWindowsSessionAnswersSurvivesADaemonRestartAndLeavesNothingWhenDestroyed` with a second case (or add `TestALocalWindowsSessionInAManagedCloneLeavesTheSelectedCheckoutAloneAndLeavesNothingWhenDestroyed` next to it) that makes a real Git repository in a temp directory, creates the session with the clone option, has the stand-in harness write a file, and checks: the file exists under `.mj\clones\<id>` and not in the selected checkout; the same worker process survives `daemon restart`; after `mj destroy` the session leaves the listing, the clone directory is gone, the process is gone, and the selected checkout has no changes (`git status --porcelain` is empty). Also run `mj simple` in that repository on Windows (in the named instance) and confirm it starts the session in a clone instead of refusing. Then run the controller tests for the touched refusals on Linux: `go/scripts/go-dev test ./internal/controller -run 'Windows|ManagedClone|RequireManaged' -count=1`. Vet for all three platforms from `go/`: `GOOS=darwin go vet ./...` and `GOOS=windows go vet ./...`; run `golangci-lint run ./...` and `gofmt -l` on changed files.

### Milestone 5: proof, default, narrowing #1791, docs

Goal: the behaviour is proven by a human-visible run and by CI, the default matches Unix, and the open issue says exactly what is left.

Work. Do the manual run described in `Purpose / Big Picture` on a real Windows computer, in a named instance, with a real harness if one is installed (the stand-in is enough if none is), and paste the transcript into `Artifacts and Notes`. Change `ManagedWorktreeOptions` so a local Windows template gets `DefaultCreate` from the project inspection as on Unix (the decision above). Push, then dispatch the Windows lane on the pushed commit: `gh workflow run go-windows.yml --ref master` (add `-f isolate=./internal/controller,./internal/targets,./cmd/mj` if the full lane is too slow for iteration), read the result with `gh run list --workflow go-windows.yml` and `gh run view <id> --log-failed`, and fix what it finds. Comment on #1791 that its scope is now Windows hosts reached over SSH, point to this plan, and keep the issue open; close #1292 if Milestone 3 has not already closed it. Update the user-facing docs under `docs/src/content/docs/` if a page describes Windows sessions running in the selected checkout (search for "selected checkout" and "managed clone"); the translated pages go stale on their own and need no same-commit update. Remove the `agent-in-progress` label. Write `Outcomes & Retrospective`.

Validation. The Windows lane passes with no `#1292` skip; the manual transcript shows the clone created, used and removed.


## Concrete Steps

All commands run from the repository root unless a directory is named. The repository is a Git worktree; do not run `git checkout -b` or rebase.

Claim the work:

    gh issue edit 1791 --add-assignee "@me" --add-label agent-in-progress
    gh issue edit 1292 --add-label agent-in-progress

Find the work (re-run these at the start of each milestone; they are cheap):

    grep -rn "#1292" go --include=*.go
    grep -n '"mkdir"\|"mv"\|"rm"\|"cp"\|"rmdir"\|"sh"\|"test"' go/internal/controller/controller_worktree.go

Build a runnable pair of binaries (from `go/`; on Windows use Git Bash, which is installed with Git for Windows):

    go/scripts/build.sh

Run focused tests (from the repository root, as `AGENTS.md` shows; paths are relative to `go/`):

    go/scripts/go-dev test ./internal/core -run ManagedWorktree -count=1
    go/scripts/go-dev test ./internal/targets -count=1
    go/scripts/go-dev test ./internal/controller -run 'Worktree|Clone' -count=1 -v

Cross-platform compile check of the test code (from `go/`):

    GOOS=darwin go vet ./...
    GOOS=windows go vet ./...

Exercise the product in an isolated instance on Windows (Git Bash; replace paths):

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance clone-test new --target localhost --project-directory 'C:\Users\you\src\app' --help
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance clone-test daemon stop

Read `--help` for the exact option names and a profile argument; the daemon-side option is `create_managed_worktree`. Expected, after Milestone 4: the session lists as running and `git -C 'C:\Users\you\src\app\.mj\clones\<id>' status` succeeds. Before Milestone 4 the same command is refused with the text "a managed clone is not yet supported on Windows targets (#1791)".

Commit and push after each validated milestone:

    git add <only the files you changed>
    git commit
    git fetch origin && git merge origin/master   # only if the push is rejected
    git push origin HEAD:master

Never use `git add -A`. End each commit message with the attribution line the session's system reminder gives.


## Validation and Acceptance

The change is accepted when all of the following hold, each as observable behaviour.

On a Windows computer with Git for Windows, an isolated daemon creates a local session with a managed clone of a real repository; the worker's working directory is `<repo>\.mj\clones\<id>`; a file the agent writes is in the clone and not in the selected checkout; the worker survives `daemon restart`; `mj destroy` leaves no clone directory, no worker process and no change in the selected checkout. This is the end-to-end test added in Milestone 4 and the manual transcript in Milestone 5.

A Windows controller that runs a container session can create, checkpoint, resume and retire its managed checkout: the 46 tests named in issue #1292 report `PASS` on Windows, and `grep -rn "#1292" go` finds nothing.

Linux and macOS behave as before: `go/scripts/go-dev test ./internal/controller ./internal/targets ./internal/core -count=1` passes on Linux; the nightly macOS lane (`go-macos.yml`) and `go.yml` stay green on the pushed commit; an SSH target still runs the same POSIX commands (the existing tests that assert the commands pass unchanged).

A Windows host reached over SSH is still refused, with a message that says so and says how to proceed.

All text added for people is translated in every catalog and `l10ncheck` reports no empty entry.


## Idempotence and Recovery

Every step is safe to repeat. The file operations are written so that a half-finished clone is recognised and removed: `createManagedCloneWithSnapshot` stages into `<root>.provisioning` and renames it into place, and refuses an occupied path; if a Windows run is interrupted, `mj destroy <session>` retires the leftover, and `RemoveTreeOnManagedTarget` on a missing path succeeds. If an isolated instance is left behind after a failed test run, stop it with `mj --instance <name> daemon stop` and verify its process exited before deleting its data directory (never delete a running process's files first). Milestone 4 is behind the owner's one function from the Plan of Work; reverting its commit restores the refusals without touching Milestones 1 to 3, which are valid on their own. Do not change any stored-record format: `ManagedWorktree` JSON is unchanged by this plan, so no migration is involved and a store never needs rewriting. If you find you need to change a persisted shape, stop and write it in the Decision Log, because `AGENTS.md` requires a classified migration for that.


## Artifacts and Notes

(Add the manual run's transcript, the Windows lane's run number, and short evidence for every entry in `Surprises & Discoveries` here.)


## Interfaces and Dependencies

No new dependency is needed. The Go standard library (`os`, `io`, `io/fs`, `path/filepath`) does the file work; Git for Windows is already required on the controller and is run through the existing `managedGitCommand`.

At the end of Milestone 2, `go/internal/targets/targets_managed_target.go` defines, in package `targets`:

    func MakeDirectoryOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string) error
    func RenameOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, from, to string) error
    func CopyFileOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, from, to string) error
    func RemoveTreeOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string) (removed bool, err error)
    func RemoveEmptyDirectoriesOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, paths ...string) error

For `core.ManagedWorktreeTargetLocal` each is done with the Go standard library and never starts a process; for `core.ManagedWorktreeTargetSsh` each runs the program it replaced, with the same `WithPurpose` text. `RemoveTreeOnManagedTarget` reports whether anything was there to remove (the clone retirement code uses that to decide whether to release build state). Add a `//sumtype:decl`-compatible exhaustive switch over the two target kinds, not an `if` with a default, so a third kind fails the sum-type check (`go/scripts/sumcheck`, run in CI).

At the end of Milestone 1, `core.ManagedWorktree.validate` and `CheckoutDirectory` choose their path rules from `w.Target`, and one predicate in `go/internal/core/session_host.go` answers "is this a safe absolute path on this machine" for both a local bare project directory and a local managed checkout.

At the end of Milestone 4 there is one function, owned by `go/internal/core` or `go/internal/targets` beside the existing host-operating-system owner, that answers "can this target template have a managed clone", and `RequireManagedCloneTarget`, the branch/base refusal and `ManagedWorktreeOptions` all call it.

The owner's engineering rules apply throughout: no fallbacks that hide a primary failure; no speculative caps (the only retry is the existing held-file retry, reusing its documented bound); report errors from every spawned task; keep any filesystem or process work off a UI event loop (the controller functions here already run in supervised background workers, and must keep doing so); keep daemon-side work short or resumable from durable state (a clone created before a daemon restart is found again from the session record and retired by `destroy`).


## Revision notes

2026-12-15: Created by the parent session at the owner's request, after the owner asked why a Windows `localhost` worker had no worktree support. The research showed the gap is a deliberate deferral (#1292, #1791) rather than a technical impossibility, so this plan turns it into milestones another agent can execute.
