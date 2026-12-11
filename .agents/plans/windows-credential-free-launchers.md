# Make credential-free mode hold on a native Windows worker (issue #1994)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It resolves GitHub issue #1994 and is a prerequisite of nothing, but `.agents/plans/windows-local-sessions.md` turns on local Windows sessions, which inherit whatever this plan concludes.


## Purpose / Big Picture

A Mjolnir session can be started "credential-free": the agent must not be able to use the person's GitHub login. On Linux and macOS the worker (`mj-worker`, the per-session program that runs the agent, staged as `hel` or `hel.exe`) enforces this with two layers. The first is environment variables it gives the agent: `GH_CONFIG_DIR` points the GitHub CLI (`gh`) at an empty configuration directory, `GIT_CONFIG_GLOBAL` points Git at a generated configuration that blanks the credential helpers for github.com, and `GIT_CONFIG_NOSYSTEM=1` hides the machine-wide Git configuration. The second is wrapper programs named `gh`, `git` and `git-ssh`, placed first on the agent's PATH, which also neutralise credential settings found inside the repository the agent works in (a repository's own `.git/config` outranks the global one), route nested Git calls (hooks, aliases) back through the policy, and stop Git's SSH from using keys or the SSH agent for GitHub hosts. The wrappers are `sh` scripts.

On Windows the environment layer works and the wrapper layer does nothing useful. The scripts are written to files named `gh` and `git` with no extension. `cmd.exe` never runs them (it resolves `git` to `git.exe`), so repository-local credential settings are not neutralised: a repository whose `.git/config` says `credential.helper = manager` hands the host's stored GitHub password to `git credential fill` even in credential-free mode (measured, below). PowerShell does worse: it finds the extensionless file first, treats it as a document, and fails with "Cannot run a document in the middle of a pipeline" or opens an "Open with" dialog, so `git` and `gh` are unusable there. The `gh` wrapper is written in every session, so this breaks `gh` in PowerShell even when credentials are allowed.

After this plan, a native Windows session's `gh`, `git` and `git-ssh` are real Windows programs placed first on PATH, so every shell (PowerShell, `cmd.exe`, Git Bash) runs them and they enforce the same policy as the Unix wrappers. To see it working: on Windows, start a credential-free session, and in PowerShell run `(Get-Command git).Source` (it names `...\bin\git.exe` inside the session's worker directory), then run `git credential fill` inside a repository whose own configuration names a credential helper; the helper is not consulted.


## Progress

- [x] (2026-12-11) Reproduced on a Windows 11 host with the worker's own setup code (`configureGitSetup(..., noGithubCredentials=true)`): measurements under Artifacts and Notes.
- [x] (2026-12-11) Claimed #1994 (assignee foundev, label `agent-in-progress`). Checked #1796 (Windows pre-push review gate, git sandbox and gh rules, assigned to Jonathan Ellis) for overlap: his Windows Git work so far is the controller-to-target `worker windows-git` request command, which does not touch the wrappers the agent sees.
- [x] (2026-12-11) Milestone 1: the launcher program in Go (`go/internal/worker/worker_launchers.go`) for `gh`, `git`, `git-ssh` and `slopcop`, with `go/internal/worker/worker_launchers_test.go` running each launcher as a real hard-linked program against a real Git and OpenSSH on every platform. A mutation check (remove the overrides) fails the leak test with the leaked password.
- [x] (2026-12-11) Milestone 2: wiring. On Windows `configureGitSetup`, `configureGitWithoutCredentials` and `ConfigureSlopcopCLI` hard-link the worker as the launchers and write `gh-launcher.json` / `slopcop-launcher.json`; `workerbin.Main` starts as a launcher when its name says so; the generated `core.sshCommand` and the `gh auth git-credential` helper are written with forward slashes. `TestPowerShellAndCmdRunTheSessionLaunchers` starts real PowerShell and `cmd.exe` with the session's PATH and passes; with the script wrappers put back it fails.
- [x] (2026-12-11) Milestone 3 (tests): four of the six `windowsLacksSessionWrappers` relay tests run on Windows now; the other two keep a precise skip reason (one drives `/bin/bash -l`; the other's fake git is a `sh` script that Git's MSYS shell reorders on PATH, which `TestGitLauncherStopsWhenTheGitOnPathRunsItAgain` covers for the launcher).
- [ ] Milestone 3 (closing): after the push, dispatch the Windows lane, comment on #1994 with the evidence and close it. Follow-ups listed under Outcomes.

## Surprises & Discoveries

- Observation: the environment layer already holds on Windows for `gh` and for Git in an ordinary repository; only repository-local configuration leaks.
  Evidence: with the worker's credential-free environment, the real `gh.exe api user` answers "To get started with GitHub CLI, please run: gh auth login" (the baseline answers the login), and `git credential fill` in a plain repository fails with "could not read Username for 'https://github.com': terminal prompts disabled". In a repository with `git config credential.helper manager`, `git credential fill` returns the keys `protocol host username password`: the host's stored password.

- Observation: PowerShell resolves a command to an extensionless file in PATH before it considers `git.exe` in a later directory, and cannot run it.
  Evidence: in the credential-free environment `(Get-Command git).Source` is `...\bin\git` (the sh script); `git credential fill | ...` fails with `CantActivateDocumentInPipeline`; a probe left an `OpenWith.exe` process (the "How do you want to open this file?" dialog) on the desktop. `cmd.exe` `where git` lists the script but its `git` runs `git.exe` (PATHEXT), skipping the wrapper.

- Observation: the Windows `GIT_ASKPASS=/bin/false` the environment layer sets is not a Windows path.
  Evidence: `error: cannot spawn /bin/false: No such file or directory` before the prompt is refused. It fails closed, so it is left as it is.

- Observation: a Git-for-Windows `sh` as the launcher's interpreter would add latency to every Git call and rewrite arguments (MSYS converts POSIX-looking arguments for native programs), which is why the Windows launchers are Go.
  Evidence: `.agents/plans/windows-go-lane-product-parity.md` Lessons ("Git for Windows' shell is MSYS, which rewrites its own command line").


- Observation (issue #2017): an empty `GH_CONFIG_DIR` does not stop the real `gh` from printing the host's login: `gh auth token` and `gh auth git-credential` read the operating system's keyring (Windows Credential Manager here; the macOS Keychain and the Secret Service elsewhere) whatever the configuration directory holds. Every other command asked checked the configuration for logged-in hosts first and refused.
  Evidence (gh 2.106.1, empty `GH_CONFIG_DIR`, token redacted): `auth token` exit 0, 40 characters; `auth token --hostname github.com` exit 0; `auth git-credential get` exit 0 with keys `protocol host username password`; `auth status` exit 1, `api user` exit 4, `repo view` exit 4, `pr list` exit 4, all "not logged in". The existing test `TestCredentialFreeGitAndGhDoNotRecoverHostOrRefreshedCredentials` asserts `gh auth token --hostname github.com` fails; it passes on Linux CI only because no keyring holds a login there, and would fail on a Mac or a Windows machine with a `gh` login.

- Observation: the Windows MSYS shell that runs a fake command (`core.InstallFakeCommand`) puts Git's own `usr/bin` and `ucrt64/bin` ahead of the PATH it was given, so a fake `git` that is first on PATH is found after the real one when a script re-runs a launcher. That is a property of the test fixture, not of the launcher.

## Decision Log

- Decision: the Windows launchers are the worker executable itself, hard-linked as `gh.exe`, `git.exe` and `git-ssh.exe` in the session's `bin` directory, and the worker selects the policy by the name it was started under.
  Rationale: `gh.exe` and `git.exe` resolve in every Windows shell, so there is no shell to bypass. A `.cmd` wrapper would mangle arguments containing `%`, `^` or `&` (batch files re-parse their command line), and an `sh` wrapper needs Git's MSYS shell on every Git call. The worker store already requires hard links (`.agents/plans/windows-local-sessions.md`, Decision Log), so no copy fallback: a failed link is an error the session reports.
  Date/Author: 2026-12-11, parent session.

- Decision: the policy is written once in Go for Windows and the Unix `sh` wrappers are left alone.
  Rationale: the Unix wrappers are shipped and proven; rewriting them is a behaviour risk with no user gain. The two implementations share their constants (the GitHub host list and the option lists) in one Go file so a host added to one is added to both, and the tests run the Go launcher on every platform against real Git, so a drift from the shell version shows as a test difference.
  Date/Author: 2026-12-11, parent session.

- Decision: no extensionless script is written on Windows any more, `slopcop` included; slopcop gets a launcher too.
  Rationale: a file PATH resolution can find but Windows cannot run breaks PowerShell, and the issue names slopcop as one of the three wrappers. The slopcop launcher exports the session's slopcop login from its login file on every call and restores the person's `XDG_CONFIG_HOME`, exactly as the script does, from `slopcop-launcher.json`.
  Date/Author: 2026-12-11, parent session.

- Decision: a credential-free `gh` refuses `auth token` and `auth git-credential`, in the Windows launcher and in the Unix script (the same two-line `case`).
  Rationale: the keyring read cannot be stopped by environment on Windows, and an agent that runs `gh auth token` reaches the host login, which the session's contract says it must not. A placeholder `GH_TOKEN` would change every gh error into "bad credentials" and still leave other hosts' keyring entries readable; refusing the two commands that read the keyring keeps `gh`'s own "not logged in" answers for everything else. This amends the earlier decision to leave the Unix scripts alone: the hole is the same there on a desktop with a keyring, and the change is one `case`, checked under a POSIX shell with a fake `gh`.
  Date/Author: 2026-12-11, parent session.

- Decision: no setup, `sshCommand` or helper path is written with a backslash.
  Rationale: Git runs `core.sshCommand` and `!` credential helpers through its own MSYS shell, which reads a backslash in an unquoted word as an escape; `C:/dir/git-ssh.exe` is accepted everywhere (`sshCommandFor`, and `filepath.ToSlash` for the helper).
  Date/Author: 2026-12-11, parent session.

- Decision: the launcher program's tests link the test binary itself, through a `TestMain` that starts as a launcher when its name says so, on every platform.
  Rationale: it runs the same program production runs (a hard link of the worker executable), against a real Git, with nothing mocked, on the Linux lane too, so the Go rules cannot drift from the script's unseen.
  Date/Author: 2026-12-11, parent session.

- Decision: no copy fallback when a hard link cannot be made, including NTFS's documented limit of 1023 links per file.
  Rationale: each setup generation of a session (one per worker start) adds up to four links to the worker executable file, and every session on the machine on the same worker build links the same store file. A new worker build is a new file (the nightly release makes one a day), so the budget of 1023 is in practice 255 generations of one build; a copy per generation would cost the worker's size every time instead, and a copy kept per worker root would cost it per session. A link that fails (limit, other volume, a file system without links) fails the session's setup with the operating system's own message, `os.Link`'s error, which for the limit reads "An attempt was made to create more links on a file than the file system supports." If it is ever seen, the remedy is a worker upgrade (a new file) or retiring old generations, not a fixed guess made now.
  Date/Author: 2026-12-11, parent session.

## Outcomes & Retrospective

The launchers are done and tested on this Windows 11 host (PowerShell 5.1, `cmd.exe`, Git for Windows 2.56, gh 2.106.1, OpenSSH 10.6). What remains, none of it blocking #1994:

A Windows slopcop launcher exists but has no Windows end-to-end beyond the in-process test; the first real use is a Windows session with a slopcop login. The tool-cache launcher scripts (`worker_runtime_tool_cache.go`, `supportsToolCache`) and the Node-entrypoint scripts (`worker_runtime_harness_launch.go`) are still POSIX scripts; a Windows worker links no tool caches and launches no Node harness today (#1792), so neither is reachable, but each needs the same treatment when it becomes reachable. The sixth wrapper test (`TestGitHelpersSurviveHarnessLoginShellsAndCredentialShapedNameScrubs`) drives `/bin/bash -l` and stays skipped on Windows. A harness on Windows can always run `C:\Program Files\Git\cmd\git.exe` by absolute path, or read the Credential Manager itself; as on Unix, credential-free mode keeps tools on PATH from picking up the person's login by accident and does not sandbox an agent that goes looking (that is #1796's sandbox).


## Context and Orientation

The worker library is `go/internal/worker`. Despite their names, `worker_runtime_unix.go` and `worker_runtime_unix_git_env.go` have no build constraint and compile on Windows. `go/internal/worker/worker_runtime_unix_git_env.go` holds the policy: `configureGitSetup` writes a launch's `bin` directory (first on the agent's PATH) and the generated `gitconfig`; `configureGitWithoutCredentials` writes the `git` and `git-ssh` wrappers and calls `credentialFreeEnvironment`; `githubCLICredentialFreeWrapper` and `githubCLITokenWrapper` are the `gh` wrapper bodies; `gitCredentialFreeWrapper` is the `git` wrapper's logic; `gitSSHWrapper` is `git-ssh`'s. `writeExecutable` in `worker_runtime_shell_environment.go` writes a script (on Windows it writes the text to a plain file). `ConfigureSlopcopCLI` writes the `slopcop` wrapper.

The worker executable's entry points are `go/cmd/mj-worker/main.go` and `workerbin.Main` in `go/internal/workerbin/main.go`. A hard link of the executable keeps working after the original is replaced by a worker upgrade, which is the behaviour wanted: one launch generation keeps the launchers it was given.

A "setup" is one launch generation's directory (`harness-git-*` under the worker root); its `bin` subdirectory holds the launchers, and `bin/..` holds `gitconfig`, `gh-without-credentials/` and `github-shell-env` (a marker file the wrappers use to recognise another session's launcher directory and drop it from PATH).


## Plan of Work

Milestone 1 writes the policy as plain Go in `go/internal/worker/worker_launchers.go` (no build constraint, so it is tested on every platform). `LauncherName` says whether a program name is `gh`, `git`, `git-ssh` or `slopcop` (on Windows, without case or `.exe`); `RunLauncher` runs it and returns the exit status. Each launcher keeps its own copy of the environment and passes the process's standard streams to the real program. The behaviour is the Unix script's, rule for rule. All of them clean PATH of the launcher's own directory and of any directory whose parent holds `github-shell-env` (another session's launchers), then find the real program there, never a file that is the launcher itself or another hard link of it. `gh` sets `GH_CONFIG_DIR` to the empty `gh-without-credentials` directory and removes the token variables (credential-free), or exports the token in the session's token file (otherwise), and in credential-free mode refuses `auth token` and `auth git-credential`. `git` stops with status 2 when `MJ_GIT_WRAPPER_PROBE` is set; removes `GIT_CONFIG_COUNT`, `GIT_SSH` and `GIT_SSH_COMMAND`; sets `GIT_CONFIG_GLOBAL`, `GIT_CONFIG_NOSYSTEM`, `GIT_TERMINAL_PROMPT` and `GIT_ASKPASS`; asks the real Git (with the marker set, in the directory and with the `GIT_DIR`/`GIT_WORK_TREE` that the command's own `-C`, `--git-dir`, `--work-tree` and `--bare` choose) for every `http.<url>.extraheader` and `credential.<url>.helper` key of the repository; and runs the real Git with `-c` overrides that blank those settings for github.com and gist.github.com, whatever URL scope the repository gave them, and that name the `git-ssh` launcher as `core.sshCommand`, with the launcher directory back first on PATH so hooks and aliases come through the policy again. `git-ssh` asks `ssh -G` for the effective host and, for github.com, gist.github.com and ssh.github.com, runs ssh with keys, passwords, the agent and connection sharing off. `slopcop` exports the login. The facts a launcher cannot compute are in `gh-launcher.json` and `slopcop-launcher.json` beside the launcher directory. Acceptance: `go/scripts/go-dev test ./internal/worker -run Launcher -count=1` passes on Windows and Linux, including a test that a repository whose own configuration names an unscoped, a github.com-scoped and a path-scoped credential helper does not reach any of them through the launcher while it does through plain Git (the control).

Milestone 2 wires the launchers in. On Windows `configureGitSetup`, `configureGitWithoutCredentials` and `ConfigureSlopcopCLI` hard-link the worker executable (`os.Executable()`) into `bin` through `installLaunchers`, write the settings files, and write the generated Git configuration's `core.sshCommand` and the `gh auth git-credential` helper with forward slashes. They no longer write extensionless scripts there; `const sessionLaunchersArePrograms` is the one place that decides. `workerbin.Main` runs the launcher first when the program was started under a launcher's name. Acceptance: `TestPowerShellAndCmdRunTheSessionLaunchers` (Windows) starts PowerShell and `cmd.exe` with the session's PATH and shows that `git` and `gh` resolve to `bin\git.exe` and `bin\gh.exe`, that `gh auth token` is refused, that a repository's configured credential helper is not reached, and that the old script wrappers make it fail.

Milestone 3 turns on what waited: four of the six relay tests that skipped on Windows under `windowsLacksSessionWrappers` run, the other two say why they still skip, and the plans and issue record the result.

## Concrete Steps

Work from the repository root. Run tests as `go/scripts/go-dev test ./internal/worker -run Launcher -count=1` and, for the Windows end-to-end test, `go/scripts/go-dev test ./cmd/mj-worker -run Launcher -count=1`. Before pushing anything the worker links, run `go/scripts/go-dev test ./internal/logfmt -count=1`: a new import reachable from `go/cmd/mj-worker` must be listed in `go/worker-build-inputs.txt` and given an entry in `goPackageCrates` in `go/internal/logfmt/logging.go` (this check already fails on master for imports of Jonathan Ellis's `workerbin` change; do not add to that, and do not fix his entries in this plan's commits).

To reproduce the leak before the change, the probe of 2026-12-11 is in Artifacts and Notes; the test `TestCredentialFreeGitLauncherStopsRepositoryCredentialHelpers` fails with `password=unscoped-secret` if the launcher's `-c` overrides are removed.


## Validation and Acceptance

Behaviour a person can verify on Windows after Milestone 2: start a native Windows session with credentials disabled; in the agent's PowerShell, `Get-Command git` names a `git.exe` under the session's worker directory; `git credential fill` (with `protocol=https` and `host=github.com` on its input) in a repository that has `credential.helper` set locally prints no `password=` line; `gh api user` says it is not logged in; `git status` and `git log` work as before; in Git Bash `git` and `gh` do the same. A session that allows credentials still has a working `gh` in PowerShell (`gh --version`).


## Idempotence and Recovery

Every step is a code change plus tests. Installing the launchers repeats safely: a launch generation has its own `bin` directory, a hard link that already exists with the same content is replaced atomically (write a link under a temporary name in the same directory, then rename), and a failed link leaves the previous generation's launchers in place and fails the launch with the reason.


## Artifacts and Notes

The probe of 2026-12-11 (Windows 11, French display language, Git for Windows 2.56 with `credential.helper=manager` in its system configuration, `gh` logged in). Baseline is the host's own environment; credential-free is the environment the worker's `configureGitSetup(noGithubCredentials=true)` builds. Only key names are printed for `git credential fill`.

    baseline        gh.exe api user                          -> foundev
    baseline        git credential fill (plain repo)         -> protocol host username password
    credential-free gh.exe api user                          -> not logged in (exit 4)
    credential-free git credential fill (plain repo)         -> fatal: terminal prompts disabled
    credential-free git credential fill (repo-local helper)  -> protocol host username password   <- leak
    credential-free powershell: Get-Command git              -> ...\bin\git (extensionless sh script, cannot run)


## Interfaces and Dependencies

In `go/internal/worker/worker_launchers.go`: `func LauncherName(program string) (name string, ok bool)`; `func RunLauncher(name string, args []string) int`; `func installLaunchers(bin string, names ...string) error` (hard links of the running executable); `func launcherPath(bin, name string) string` (adds `.exe` on Windows); `func sshCommandFor(bin string) string` (Git's `core.sshCommand`, one owner for the config file and the launcher); `func ghCommandReadsStoredLogin(args []string) bool`; `ghLauncherSettings` and `slopcopLauncherSettings` with `writeLauncherSettings`. `go/internal/workerbin/main.go` calls `LauncherName` and `RunLauncher` first in `Main`. Dependencies are the standard library and `core.RunWithInput`, `core.RunInteractive` and `core.PosixQuote`; no new package, so `go/worker-build-inputs.txt` is unchanged.
