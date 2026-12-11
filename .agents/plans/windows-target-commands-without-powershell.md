# Run Mjolnir's Windows target commands without PowerShell

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It supports GitHub issues #1792, #1793, #1795 and #1798.


## Purpose / Big Picture

Mjolnir's daemon reaches a Windows computer over SSH (an SSH target with `os = "windows"`) to run a session worker, `hel.exe`. Many of the commands it sends are Windows PowerShell 5.1 scripts. PowerShell kept producing defects in review: no long-path support in its file cmdlets, errors that don't stop a script, output decoded with the console code page, files opened without delete sharing, non-atomic `Move-Item`. The repository owner decided on 2026-12-10 that Mjolnir runs no PowerShell on Windows targets. Every target-side step must run a program directly: a `hel.exe` worker subcommand (Go, which handles long paths, UTF-8, share modes and atomic renames natively), `tar.exe` for uploads, or `git.exe`.

Four parallel Windows plans remove PowerShell from the files they own. This plan removes it from the remaining files, which no other plan owns, and then deletes the PowerShell command builders so no new use can appear. After this plan, `rg -n -i 'powershell' go/internal --glob '!*_test.go'` finds no command Mjolnir sends to a Windows target. The user's own interactive shell on a Windows worker (`!` commands and the session terminal, `go/internal/worker/user_shell_windows.go`, `session_terminal_windows.go`, `WindowsTerminalShell`) and local Windows-controller features (`go/internal/chat/clipboard.go`, `go/internal/cli/dashboard_surface.go`) are out of scope, as are PowerShell tools a harness or the agent runs on its own.


## Progress

- [x] (2026-12-11 00:30Z) Mapped every PowerShell use (report `.mj/agents/027f610d13f55814d32473816df6f2ec/powershell-map.md`, not checked in); plan written.
- [x] Milestone 1: platform probe and home lookup without PowerShell.
- [ ] Milestone 2: bare project validation and remote Git without PowerShell.
- [ ] Milestone 3: after the other tracks have removed their uses, delete the PowerShell target builders and helpers; prove no target use remains.


## Surprises & Discoveries

- Expanding USERPROFILE in the outer cmd lets metacharacters be parsed as commands by the inner cmd. The `set USERPROFILE` builtin prints it as data; its `/c` argument still needs quotes because OpenSSH otherwise appends a stray quote.

- Observation: Windows OpenSSH may start a non-interactive command outside the user's home directory. Relative worker paths therefore explicitly change to `%USERPROFILE%`; `cmd.exe` expands `%VAR%` references even inside double quotes.
  Evidence: `.agents/plans/native-windows-worker-mvp.md` ("Surprises & Discoveries").
- Observation: Windows OpenSSH passes raw bytes unchanged to a native program's standard input; a 131,072-byte transfer matched its SHA-256 (upgrade track, 2026-12-10). The ~4 KiB stall the MVP found was PowerShell's own stdin reader.


## Decision Log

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
- Decision: bare project validation runs `git -C <path> rev-parse --verify HEAD` directly. Git's own failure (the directory is missing, or isn't a repository, or has no commits) is the answer. A path containing `%` (or any character `cmd.exe` cannot pass literally) is refused with a clear message naming the character, because `cmd.exe` expands `%` even inside quotes.
  Rationale: one native program; `%` in a Windows directory name is rare, and refusing visibly beats a silently wrong path.
  Date/Author: 2026-12-10, parent session.
- Decision: remote Git commands whose arguments contain `%` or `"`, or that need environment overrides, run through a `hel.exe` worker subcommand that reads `{args, env}` as JSON on standard input and runs `git.exe` with exactly those arguments. Commands without such characters keep the existing direct builder. Before a worker exists on the host, such a command is refused with a clear message.
  Rationale: standard input carries bytes unchanged, so nothing passes through `cmd.exe`'s `%` expansion; a worker is present for every Git operation after session creation.
  Date/Author: 2026-12-10, parent session.


## Outcomes & Retrospective

None yet.


## Context and Orientation

Read `AGENTS.md` first. Windows target commands are built in `go/internal/core/targets_windows_ssh.go`. It has a direct-command builder (`SSHWindowsDirectCommand` and `SSHWindowsDirectCommandInHome`, which start one program through the `cmd.exe` default shell and refuse arguments containing `%` or `"`) and PowerShell builders (`PowershellEncodedCommand`, `PowershellLiteral`, `PowershellNativeCall`, `windowsPowershell`, `SSHWindowsPowershellCommand`, `SSHWindowsProbeCommand`, and the start marker in `windowsLineWithStartMarker`). The uses this plan owns:

- `go/internal/targets/targets_platform.go:83-98` (`SSHPlatformProbe`, `ProbeSSHPlatform`): reads the OpenSSH `DefaultShell` registry value and the processor architecture during the first contact with a host, before any worker exists there.
- `go/internal/buildcache/cache_host.go:67-73, 282-313` (`CacheHost.Home`): finds the Windows home directory, possibly before any worker exists.
- `go/internal/core/targets_ssh.go:740-762, 783-799` (`ValidateBareProjectDirectory`, `windowsProjectValidationScript`): checks a project directory is a Git repository with a commit, during session setup and before a worker exists.
- `go/internal/targets/targets_remote_git.go:24-57` (`windowsGitCommand`): uses PowerShell when an argument contains `%` or `"` or environment overrides are needed; otherwise it already uses the direct builder.

The other four plans remove PowerShell from their own files: the upgrade plan (`.agents/plans/windows-worker-upgrade.md`) from `go/internal/workerstaging/worker_binary_windows_host.go`, `worker_binary_upgrade.go`, `go/internal/targets/targets_windows_worker.go` and the staging and control code in `targets_worker_daemon.go`; the suspend/resume plan (`windows-worker-suspend-resume-move.md`) from `targets_cleanup.go`, its relay-clearing and reset code, and its checkpoint commands. Milestone 3 here waits for those.

The Windows test computer is `jbell@minastirith.lan` (Windows 11 x64, OpenSSH with `cmd.exe` as default shell, Git for Windows, no Go).


## Parallel work and file ownership

This plan owns `go/internal/targets/targets_platform.go`, `go/internal/buildcache/cache_host.go`, the Windows project validation in `go/internal/core/targets_ssh.go`, `go/internal/targets/targets_remote_git.go`, the PowerShell builders in `go/internal/core/targets_windows_ssh.go` (not `WindowsTerminalShell`, which is the user's terminal), and the new Git subcommand's declaration and dispatch in `go/internal/workerbin` (shared with other tracks: add only your own entries). Do not edit files the other four plans own. Merge conflicts are resolved by whoever pushes second.


## Plan of Work

Milestone 1 replaces the platform probe and the home lookup per the Decision Log. Keep the existing refusal semantics: a host whose default shell isn't `cmd.exe` is refused with a message that names the fix. Test on `minastirith`: the probe returns the architecture; a command run under a non-`cmd` shell (simulate by running the probe's command through `powershell -c` or `bash -c` locally on the host only to produce the literal output, then feed that text to the parser in a unit test) is refused; the home lookup returns the exact home. For non-ASCII, test the UTF-16 decoding with `cmd /d /u /c "set X=<non-ASCII> & echo %X%"` on the host.

Milestone 2 replaces project validation with direct `git -C` and adds the `hel.exe` Git subcommand for arguments the direct builder refuses. Read the subcommand's JSON from stdin, run `git.exe` with exactly that argv and environment, stream output and exit status back, and never use a shell. Test both on `minastirith`, including a Git format string containing `%` and an environment override.

Milestone 3 runs after the other plans have landed their removals. Delete the PowerShell target builders and helpers from `targets_windows_ssh.go` and any test that exists only for them, keeping `WindowsTerminalShell`. Then show `rg -n -i 'powershell' go/internal --glob '!*_test.go'` lists only the out-of-scope files named in Purpose.


## Concrete Steps

Work in your own detached worktree (`git worktree add --detach .mj/worktrees/win-no-ps origin/master`, from the repository root). Run `ssh`, `scp`, `gh` and `go test` outside the restricted sandbox. Fast checks from `go/`: `scripts/go-dev build ./...`, focused `scripts/go-dev test`, `scripts/go-dev vet`, `GOOS=windows go vet` and `GOOS=darwin go vet` on changed packages, `gofmt -l`, and `mise exec -- golangci-lint run ./...`. Native Windows tests: cross-compile with `GOOS=windows GOARCH=amd64 go test -c -o bin/wintest/<pkg>.test.exe ./internal/<pkg>`, copy to a scratch directory under `%TEMP%` on `minastirith`, run with `-test.run` and `-test.v`, and delete the scratch directory afterwards. Never touch `%USERPROFILE%\.local\share\hel` by hand. Commit each milestone; the parent runs reviews (send the parent the worktree path and SHA with the worktree clean of tracked edits); push with `git push origin HEAD:master` after a clean review, merging (never rebasing) when rejected, with a re-review if you resolved conflicts.


## Validation and Acceptance

Milestone 1: the platform probe and home lookup pass native tests on `minastirith`, including the non-`cmd` refusal and UTF-16 decoding of a non-ASCII value. Milestone 2: project validation and a `%`-containing Git command with an environment override pass natively. Milestone 3: the `rg` check above shows no target PowerShell, and `go build ./...` succeeds with the builders gone.


## Idempotence and Recovery

All changes are code; native tests use scratch directories that can be deleted at any time.


## Artifacts and Notes

On minastirith, the architecture probe returned `AMD64` and the home probe decoded to `C:\Users\jbell`. Native `TestWindowsPlatformProbeRefusesNonCmdShell`, `TestAWindowsHostsHomeIsReadAsUTF16AndExpandsTildePaths`, and `TestWindowsCmdHomeOutputPreservesUnicode` passed.


## Interfaces and Dependencies

At the end, `go/internal/core/targets_windows_ssh.go` has no PowerShell builder except `WindowsTerminalShell`, and the worker has a Git subcommand that takes its arguments and environment as JSON on standard input.


Revision note (2026-12-10, first version): written by the parent session from the PowerShell map, after the owner's no-PowerShell decision.
