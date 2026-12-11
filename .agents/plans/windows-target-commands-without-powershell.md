# Run Mjolnir's Windows target commands without PowerShell

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It supports GitHub issues #1792, #1793, #1795 and #1798.


## Purpose / Big Picture

Mjolnir's daemon reaches a Windows computer over SSH (an SSH target with `os = "windows"`) to run a session worker, `hel.exe`. Many of the commands it sends are Windows PowerShell 5.1 scripts. PowerShell kept producing defects in review: no long-path support in its file cmdlets, errors that don't stop a script, output decoded with the console code page, files opened without delete sharing, non-atomic `Move-Item`. The repository owner decided on 2026-12-10 that Mjolnir runs no PowerShell on Windows targets. Target-side steps run `hel.exe` subcommands and `tar.exe` for uploads. The platform and home probes use cmd builtins by necessity before hel.exe is available; hostname and the doctor’s `git --version` also run before staging.

Four parallel Windows plans remove PowerShell from the files they own. This plan removes it from the remaining files, which no other plan owns, and then deletes the PowerShell command builders so no new use can appear. After this plan no command Mjolnir sends to a Windows target uses PowerShell. The user's own interactive shell on a Windows worker (`!` commands and the session terminal, `go/internal/worker/user_shell_windows.go`, `session_terminal_windows.go`, `WindowsTerminalShell`) and local Windows-controller features (`go/internal/chat/clipboard.go`, `go/internal/cli/dashboard_surface.go`) are out of scope, as are PowerShell tools a harness or the agent runs on its own.


## Progress

- [x] (2026-12-11 00:30Z) Mapped every PowerShell use (report `.mj/agents/027f610d13f55814d32473816df6f2ec/powershell-map.md`, not checked in); plan written.
- [x] Milestone 1: platform probe and home lookup without PowerShell.
- [x] Milestone 2: Git and validation use the pinned read-only store runner; create preparation and one retry run outside admission.
- [x] Milestone 3: deleted unused target PowerShell builders and verified no production callers remain.


## Surprises & Discoveries

- Expanding USERPROFILE in the outer cmd lets metacharacters be parsed as commands by the inner cmd. The `set USERPROFILE` builtin prints it as data; its `/c` argument still needs quotes because OpenSSH otherwise appends a stray quote.

- Observation: Windows OpenSSH may start a non-interactive command outside the user's home directory. Relative worker paths therefore explicitly change to `%USERPROFILE%`; `cmd.exe` expands `%VAR%` references even inside double quotes.
  Evidence: `.agents/plans/native-windows-worker-mvp.md` ("Surprises & Discoveries").
- Observation: Windows OpenSSH passes raw bytes unchanged to a native program's standard input; a 131,072-byte transfer matched its SHA-256 (upgrade track, 2026-12-10). The ~4 KiB stall the MVP found was PowerShell's own stdin reader.


## Decision Log

- Decision: inspect the project read-only first, then prepare the pinned helper outside the validation deadline only on a confirmed unpublished helper, and retry once. A missing startup pin or transport failure is not a publication miss. Fresh create retains pre-admission preparation for rollback, after the existing pure input check.
  Rationale: owner selected `inspect_first_then_land` after the round 3 check-in; a warm preflight must not take the store lock.
  Date/Author: 2026-12-11, owner and parent.

- Windows Move is currently refused; when it is enabled, destination validation must prepare the pinned helper outside admission before using the read-only Git runner.
  Date/Author: 2026-12-11, parent.

- Decision: project preflight and catalog discovery share the same inspect-then-prepare wrapper, which pauses the validation deadline only during required helper preparation; fresh create reuses its existing pre-admission helper preparation and retries the entire admission once after a confirmed missing helper. Local Windows project handling remains direct and unchanged. Git execution and validation select Windows in shared target/staging code, not at each caller.
  Date/Author: 2026-12-11, parent and implementer.

- Use `cmd /d /u /c "set USERPROFILE"` and parse the exact variable name, case-insensitively. It does not interpolate the value into a command line. Windows architecture parsing is shared by both platform-probe callers.

- Decision: no PowerShell in any command Mjolnir sends to a Windows target. The user's own shell and local controller features are out of scope.
  Rationale: repository owner, 2026-12-10, after PowerShell 5.1 defects in many review rounds.
  Date/Author: 2026-12-10, repository owner.
- Decision: the platform probe runs `echo %PROCESSOR_ARCHITECTURE%` through the default shell, with nothing else. If the output is a known architecture (`AMD64`, `ARM64`), the default shell is `cmd.exe` and the architecture is known. If it is the literal text `%PROCESSOR_ARCHITECTURE%`, the host may not be Windows or the default shell may not be `cmd.exe`, and the probe refuses with a message telling the user to make `cmd.exe` the OpenSSH default shell (remove the `DefaultShell` value under `HKLM\SOFTWARE\OpenSSH`) and offering the exact command.
  Rationale: one native command answers both questions the PowerShell probe asked (registry `DefaultShell` and architecture), and Mjolnir's direct commands need `cmd.exe` as the shell anyway.
  Date/Author: 2026-12-10, parent session.
- Decision: the home lookup runs `cmd /d /u /c "set USERPROFILE"`, and the controller decodes the output as UTF-16LE.
  Rationale: `/u` makes `cmd.exe` write the output of its built-in commands as UTF-16, so a non-ASCII user name survives without depending on the console code page (the code-page problem the suspend/resume track hit with PowerShell).
  Date/Author: 2026-12-10, parent session.
- Decision: all Windows remote Git and bare project validation use a Git subcommand of the daemon build's `hel.exe` in `.local\share\hel\worker-binaries\<sha256>\hel.exe`. The upgrade track owns the shared runner in `go/internal/workerstaging`, which invokes the home-relative binary and, if no worker start marker appears, publishes this build and retries once. Suspend/resume reuses that runner. Every subcommand first writes `hel-run-start`, then ends stderr with `hel-run-exit: <n>` and exits n. The writer inserts one newline before the exit marker and the runner strips that delimiter and both markers, preserving stdout and the exact stderr; a start without a trailer is abnormal and is never retried. A missing image or failed cd has no start marker. A running image needs no pin.
  Rationale: all existing RemoteGitExecutor callers run before a session exists and pass environment overrides; refusing before session worker upload breaks session creation.
  Date/Author: 2026-12-10, parent session.
- Decision: pass a base64url JSON request in one argument, containing Git arguments and environment or a project-validation path. The command-line builder enforces cmd's length limit. The subcommand runs Git directly; missing paths and non-directories return status 44 with the existing missing-directory sentinel; Git failures retain their status and diagnostic.
  Rationale: all executor entry points can carry arguments, without changing their stdin interface; request contents never enter cmd parsing.
  Date/Author: 2026-12-10, parent session.
- Decision: add `go/internal/core/windows_git_request.go` for the shared request encoding and validation status, shared by the controller and worker.
  Rationale: the controller, worker and staging runner need the same contract; these files are not assigned to another track.
  Date/Author: 2026-12-10, implementer.


## Outcomes & Retrospective

Git discovery and validation run the daemon-pinned helper without publication under admission. The create regression covers one eviction and a second miss; preflight and historical discovery prepare a missing helper, and a slow upload is excluded from the validation deadline; the old target PowerShell builders have no remaining production callers. Interactive Windows shells and local clipboard/toast operations remain as scoped.


## Context and Orientation

Read `AGENTS.md` first. Windows target commands are built in `go/internal/core/targets_windows_ssh.go`. It has a direct-command builder (`SSHWindowsDirectCommand` and `SSHWindowsDirectCommandInHome`, which start one program through the `cmd.exe` default shell and refuse arguments containing `%` or `"`) and PowerShell builders (`PowershellEncodedCommand`, `PowershellLiteral`, `PowershellNativeCall`, `windowsPowershell`, `SSHWindowsPowershellCommand`, `SSHWindowsProbeCommand`, and the start marker in `windowsLineWithStartMarker`). The uses this plan owns:

- `go/internal/targets/targets_platform.go:83-98` (`SSHPlatformProbe`, `ProbeSSHPlatform`): probes cmd expansion and processor architecture during first contact, before any worker exists.
- `go/internal/buildcache/cache_host.go:67-73, 282-313` (`CacheHost.Home`): finds the Windows home directory, possibly before any worker exists.
- `go/internal/core/targets_ssh.go:740-762, 783-799` (`ValidateBareProjectDirectory`, `windowsProjectValidationScript`): checks a project directory is a Git repository with a commit, during session setup and before a worker exists.
- `go/internal/targets/targets_remote_git.go:24-57` (`windowsGitCommand`): uses PowerShell when an argument contains `%` or `"` or environment overrides are needed; otherwise it already uses the direct builder.

The other four plans remove PowerShell from their own files: the upgrade plan (`.agents/plans/windows-worker-upgrade.md`) from `go/internal/workerstaging/worker_binary_windows_host.go`, `worker_binary_upgrade.go`, `go/internal/targets/targets_windows_worker.go` and the staging and control code in `targets_worker_daemon.go`; the suspend/resume plan (`windows-worker-suspend-resume-move.md`) from `targets_cleanup.go`, its relay-clearing and reset code, and its checkpoint commands. Milestone 3 here waits for those.

The Windows test computer is `jbell@minastirith.lan` (Windows 11 x64, OpenSSH with `cmd.exe` as default shell, Git for Windows, no Go).


## Parallel work and file ownership

This plan owns `go/internal/targets/targets_platform.go`, `go/internal/buildcache/cache_host.go`, the Windows project validation in `go/internal/core/targets_ssh.go`, `go/internal/targets/targets_remote_git.go`, the PowerShell builders in `go/internal/core/targets_windows_ssh.go` (not `WindowsTerminalShell`, which is the user's terminal), and the new Git subcommand's declaration and dispatch in `go/internal/workerbin` (shared with other tracks: add only your own entries). Do not edit files the other four plans own. Merge conflicts are resolved by whoever pushes second.


## Plan of Work

Milestone 1 replaces the platform probe and the home lookup per the Decision Log. Keep the existing refusal semantics: a host whose default shell isn't `cmd.exe` is refused with a message that names the fix. Test on `minastirith`: the probe returns the architecture; a command run under a non-`cmd` shell (simulate by running the probe's command through `powershell -c` or `bash -c` locally on the host only to produce the literal output, then feed that text to the parser in a unit test) is refused; the home lookup returns the exact home. For non-ASCII, set the environment for the cmd child and read it with `cmd /d /u /c "set USERPROFILE"`.

Milestone 2 builds the Git and validation subcommands and tests them natively now. Wire the landed shared worker-store runner, and route all Windows remote Git and bare validation through it. Test on minastirith, including `%`, quotes, an environment override, missing and non-repository paths, and missing worker publication.

Milestone 3 runs after the other plans have landed their removals. Delete the PowerShell target builders and helpers from `targets_windows_ssh.go` and any test that exists only for them, keeping `WindowsTerminalShell`. Then prove no command sent to a Windows target uses PowerShell, accounting for comments, catalogs and lockfiles separately.


## Concrete Steps

Work in your own detached worktree (`git worktree add --detach .mj/worktrees/win-no-ps origin/master`, from the repository root). Run `ssh`, `scp`, `gh` and `go test` outside the restricted sandbox. Fast checks from `go/`: `scripts/go-dev build ./...`, focused `scripts/go-dev test`, `scripts/go-dev vet`, `GOOS=windows go vet` and `GOOS=darwin go vet` on changed packages, `gofmt -l`, and `mise exec -- golangci-lint run ./...`. Native Windows tests: cross-compile with `GOOS=windows GOARCH=amd64 go test -c -o bin/wintest/<pkg>.test.exe ./internal/<pkg>`, copy to a scratch directory under `%TEMP%` on `minastirith`, run with `-test.run` and `-test.v`, and delete the scratch directory afterwards. Never touch `%USERPROFILE%\.local\share\hel` by hand. Commit each milestone; the parent runs reviews (send the parent the worktree path and SHA with the worktree clean of tracked edits); push with `git push origin HEAD:master` after a clean review, merging (never rebasing) when rejected, with a re-review if you resolved conflicts.


## Validation and Acceptance

Milestone 1: the platform probe and home lookup pass native tests on `minastirith`, including the non-`cmd` refusal and UTF-16 decoding of a non-ASCII value. Milestone 2: project validation and a `%`-containing Git command with an environment override pass natively; a missing store worker and failed cd are retried once, while a Git status 1 with a trailer and a killed command with a start marker are not retried. Milestone 3: no target command uses PowerShell and `go build ./...` succeeds with the builders gone.


## Idempotence and Recovery

All changes are code; native tests use scratch directories that can be deleted at any time.


## Artifacts and Notes

On minastirith, the architecture probe returned `AMD64` and the home probe decoded to `C:\Users\jbell`. Native Git request tests passed for a percent format, metacharacters in an environment override, a repository, a missing directory and a non-repository. Native runner tests passed for missing binary, failed cd, status 1 and termination after start. Native `TestWindowsPlatformProbeRefusesNonCmdShell`, `TestAWindowsHostsHomeIsReadAsUTF16AndExpandsTildePaths`, and `TestWindowsCmdHomeOutputPreservesUnicode` passed.


## Interfaces and Dependencies

At the end, `go/internal/core/targets_windows_ssh.go` has no PowerShell builder except `WindowsTerminalShell`; the worker Git subcommand takes a base64url JSON request argument; Git, validation and suspend/resume use the shared store runner.


Revision note (2026-12-10, first version): written by the parent session from the PowerShell map, after the owner's no-PowerShell decision.
