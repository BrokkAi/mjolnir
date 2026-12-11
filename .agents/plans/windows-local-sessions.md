# Run native Windows sessions on a Windows controller

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It implements the owner's decision of 2026-12-11 recorded in `.agents/plans/windows-go-lane-product-parity.md` (Decision Log) and resolves GitHub issue #1291.


## Purpose / Big Picture

Mjolnir's daemon (`mj daemon-run`, the "controller") runs on the user's computer and starts sessions, each with a worker process (`mj-worker`, staged as `hel` or `hel.exe`) that runs a coding agent ("harness", such as Claude Code or Codex). On Linux and macOS the daemon can run a session's worker on its own machine: the `localhost` target, called "local bare" in the code (`core.TargetTemplateLocalBare`, recorded as `core.TargetLocatorLocalBare{WorkerRoot}`). On Windows it cannot. `core.HostRunsWorkers` is false there, so a Windows user's sessions must run in a Linux container (Docker Desktop) or on another machine over SSH. A Windows machine reached over SSH can run a native Windows worker today (`.agents/plans/native-windows-worker-mvp.md`), but the Windows machine the daemon itself runs on cannot.

After this plan, a Windows user runs `mj new --target localhost --project-directory C:\src\app` and gets a native Windows session on their own computer: the worker and the harness run as Windows programs in that checkout, exactly as a native Windows session over SSH does, without SSH. The owner chose this over testing the shared lifecycle code on a stand-in container, because few containers run Windows in practice: a session that works natively on Windows can only run on that machine or on another Windows machine.

To see it working: on a Windows computer with Git for Windows and a harness on PATH, install the build, run `mj new --target localhost --project-directory <a Git checkout> --profile <a profile>`, and watch the session start, answer a prompt, and stop with `mj destroy`. In CI, the Windows lane runs the 238 controller, daemon and targets tests that today skip with `skipLocalBareOnWindows` (#1291), and they pass.


## Progress

- [x] (2026-12-11 02:30Z) Reconnaissance of what exists and what is missing (summarised in Context and Orientation; the full report was an agent's and is not checked in).
- [x] (2026-12-11 06:00Z) Milestone 1 (5e7445359): `sessionHostOS` in `go/internal/core/session_host.go` owns the session host's operating system; `TargetsTargetLocator.HostOS()`, `TargetRuntimeSettings.HostOS()` and the templates' `HostOS()` (renamed from `SSHHostOS`, no alias) ask it. `HostRunsWorkers` became `LocalSessionsAvailable` (false on Windows until Milestone 4), `LocalProfileProbes`, `StagedLoginMayLink` and `NativeWorkerRunsHere`. Local bare worker roots and project directories use host path rules (`ValidateLocalBareProjectPath`). Provisioning a local bare session on Windows refuses with `LocalSessionsUnavailableNotice` (translated).
- [x] (2026-12-11 06:00Z) Milestone 2 (e68b5f2c7): the local worker requirement names the Windows triple on Windows, `SelectNativeWorker` finds `mj-worker.exe`, the local platform comes from GOOS/GOARCH (`targets.LocalPlatform`), and the Windows release archive carries `mj-worker.exe` (the 3.4.0 release's Windows packaging built it and ran its `worker build-id` self-check). Windows runs 48708917435, 48716392511, 48720982371; fixture fixes d5218f91c, 1e4ebacff, b62c35c36.
- [x] (2026-12-11 08:55Z) Milestone 3 in code (a2c0fa05b, merged in d143a715a), not yet proven on Windows. `targets.WindowsTarget` (`go/internal/targets/targets_windows_target.go`; `WindowsTargetOf(locator)` gives an SSH machine or this machine) is the one answer to "Windows host, and which one", asked by `workerstaging.WindowsHost`, the control commands and the relay plan. On this machine launch, proxy, liveness, holder and stop are `hel.exe worker ...` argv without `ssh` (the launch is marked `Detaches`, so it gets no job). Staging copies the three JSON files and publishes the binary through the upgrade track's Windows store (`PublishAndLinkWindowsWorker`, digest checked, hard link into the root). The readiness probe, the read-only diagnosis and the exit record are Go file reads plus `hel.exe worker holder` (`WorkerRecoveryPlan.ExitRecord` is now `*targets.WorkerExitRecordRead`; `WorkerExitRecordCommand` became `WorkerExitRecordReadOf`). A root without `hel.exe` answers as a POSIX root without `hel` does (dead, nothing to stop), so a create that failed before staging can still be destroyed. Cleanup, relay-state clear, worker reset and borrowed-child cleanup of a local Windows root are a control-plan step: the worker's `stop` / `stop --kill` ends its job, then `os.RemoveAll`, retried only while Windows reports a file held by another process. `PreflightHarness` lost its `managed` switch and asks `TemplateHarnessRuntimePolicy`. The Milestone 1 provisioning refusal and `LocalSessionsUnavailableNotice` are gone; `LocalSessionsAvailable` is still false on Windows, so `localhost` is not offered yet. End-to-end test: `TestALocalWindowsSessionAnswersAndLeavesNothingWhenDestroyed` in `go/cmd/mj/local_session_test.go` (Windows only; builds a stamped worker in `worker_build_test.go`, runs the test binary as a stand-in `kimi.exe` from `stand_in_harness_test.go` via `TestMain`, configures `[targets.localhost] kind = "bare"` explicitly, creates, prompts, destroys, and checks no root or process is left). Linux: targets, sessionruntime and workerlaunch pass whole; vet for three platforms, gofmt, golangci-lint, l10n and logfmt pass. First Windows run: 48750285513 (isolated `./cmd/mj ./internal/targets ./internal/workerstaging` on d143a715a), not yet read.
- [ ] Milestone 4, status on a Windows 11 host (2026-12-11, Ryan's PC, French display language, not elevated): steps (1) and (2) below are done and pushed (1c1580fb8). Run 48750285513's failure was the test, not the product: `mj destroy` answers once the daemon has accepted it, and the test asserted that the root was gone at once, then failed and stopped the daemon mid-destroy; it now waits for the session to leave the listing. `TestALocalWindowsSessionAnswersSurvivesADaemonRestartAndLeavesNothingWhenDestroyed` passes natively: same worker pid across `daemon restart`, a second answer, nothing left after destroy. Step (3), the flip, follows the owner's decision recorded above (2026-12-11: a Windows controller runs local sessions) once its gate, the restart proof, held. It goes out with #1788 (no owner-only ACLs) still open, and with #1994 confirmed and fixed in the same push (credential-free mode was bypassed on Windows through a repository's own credential helper and through `gh auth token`; the session's `gh`, `git`, `git-ssh` and `slopcop` are now programs, see `.agents/plans/windows-credential-free-launchers.md`): a local session inherits whatever #1788 concludes, and `go/internal/core/confined_path_windows.go` no longer says that a Windows controller runs no local sessions. The change removes `core.LocalSessionsAvailable` and `core.NativeWorkerRunsHere` (their product sites now offer `localhost` unconditionally: `Config.WithLocalTargets`, setup, machine detection, `mj doctor`), drops the `[targets.localhost]` section from the end-to-end test's config, rewrites the 11 test files' `core.LocalSessionsAvailable` checks to `runtime.GOOS == "windows"` so the #1291 skips stay, and reworded the two `mj new` refusal strings (es, fr, pt-BR filled). Cleanup, relay-state clear, worker reset and borrowed-child cleanup are done (in Milestone 3's commit, because destroy is part of Milestone 3's acceptance). The migration concern below is settled: `mj migrate receive` refuses on Windows ("host migration only supports Unix hosts"), so a POSIX store's local bare records never reach a Windows daemon. Steps (1) and (2) below are done; (3) and (4) are done by the flip's commit. The list as it stood: (1) read run 48750285513 and fix what it finds; (2) extend the end-to-end test with a daemon restart: rename it `TestALocalWindowsSessionAnswersSurvivesADaemonRestartAndLeavesNothingWhenDestroyed`, after the first answer run `daemon restart`, wait for running, require the same worker pid and that it still exists, send a second prompt; (3) flip `LocalSessionsAvailable` to true on Windows and, in the same commit, drop the explicit `[targets.localhost]` from the test's config, remove the "A Windows machine runs no sessions itself" sentence in `refuseUnknownTarget` (`go/internal/cli/api_commands.go`), and switch the three `skipLocalBareOnWindows` helpers and the dozen or so direct `!core.LocalSessionsAvailable` checks in tests to `runtime.GOOS == "windows"` so about 238 `#1291` tests do not un-skip before Milestone 5 (re-grep after merging: upstream fb66eb034, 11782fc99 and 255065fbc already lifted some); (4) setup, machine detection and doctor (`go/internal/setup/setup.go`, `go/internal/daemon/daemon_machine.go`, `go/internal/setup/doctor.go`), translating any new text.
- [ ] Milestone 5: lift the `skipLocalBareOnWindows` tests and fix what they find.
- [ ] Milestone 6: end-to-end proof on Windows and documentation.


## Surprises & Discoveries

- Observation: the strict host-path rule for local bare roots broke about 50 Windows tests whose fixtures used POSIX roots such as `/workers/x`, which the old target-path check accepted on Windows. Roots the store or cleanup validates now come from `core.LocalPathFixture`; tests whose subject is a Unix local bare session (Move, resume, managed clones, the launch record, the POSIX launch and cleanup scripts, the managed-harness upgrade preflight, the phone preflight golden, raw import) skip on Windows under #1291 and belong to Milestone 5.
  Evidence: Windows runs 48708917435 and 48716392511.

- Observation: a store migrated from a POSIX machine holds that machine's local bare roots until `ApplyStoreMigration` rewrites them to ssh-host-bare; the rewrite works on rows without validation, so it is fine, but nothing else may load such a record with validation on a Windows receiver before the rewrite. Checked in Milestone 4: it cannot arise, because `mj migrate receive` refuses on Windows.

- Observation (Milestone 3, not yet seen on Windows): `hel.exe worker launch` starts `worker run` with `CREATE_BREAKAWAY_FROM_JOB`. If the daemon runs inside a job that forbids breakaway, as the Actions runner may, the launch fails with "enclosing Windows Job Object does not allow CREATE_BREAKAWAY_FROM_JOB". Also unproven: that the worker finds `kimi` on the profile's `PATH`, and that the stand-in's ACP answers satisfy the Kimi adapter.

- Observation: dead-worker recovery still runs POSIX scripts on this machine for a local Windows session (binary refresh, launch refresh, the digest check), and so do `WorkerRecoveryCommand`, `DirectoryPresenceCommand` and `InspectWorkerReceipts`, which only resume, park and Move reach. On an SSH Windows host the same scripts are refused; porting them is the worker-upgrade track's job (#1793, `.agents/plans/windows-worker-upgrade.md`). Until then a local Windows session reaching them runs `sh` here and depends on what is on `PATH`.

- Observation: `TestStoredProfileContentThatCannotBeCopiedFailsTheUpload` (workerstaging) fails in the agent container because it makes a file unreadable with `chmod 000` and the container runs as root, which can still read it. Not a Windows or Milestone 3 defect; CI does not run as root.

- Observation: `PreflightHarness` still runs `sh -lc` for a managed local template, and its own `managed` switch duplicates `HarnessRuntimePolicy` (two predicates for one question). Milestone 3 removes both.

- Observation: `targetTemplateValidate` would have refused local bare on Windows ("a Windows SSH machine runs a bare harness only"); it now asks the SSH connection's operating system directly.

- Observation: none of the existing Windows gates would see a local session. `TargetsTargetLocator.HostOS()` (`go/internal/core/targets.go`, around line 4896), `TargetRuntimeSettings.HostOS()` (`go/internal/core/state_target_runtime.go`, around line 103), the template's `SSHHostOS()` (`go/internal/core/config_targets.go`, `targetTemplateSSHHostOS`) and `workerstaging.WindowsHost()` (`go/internal/workerstaging/worker_binary_windows_host.go`) answer POSIX for every non-SSH target. Flipping `HostRunsWorkers` alone would send a local Windows session down the Unix path (`sh -c`, `nohup`, `ln`, `uname`, a Managed harness the Windows worker refuses).
  Evidence: reconnaissance on 2026-12-11, questions 1 and 3.

- Observation: the Windows release ships no Windows worker. `scripts/package-release.sh` puts only the Linux musl worker in the Windows zip ("drives containers and SSH targets only"), and the local worker search would pick that Linux binary on Windows.
  Evidence: `scripts/package-release.sh` around lines 114 and 266; `WorkerBinaryRequirementLocalHost.Triple` and `SelectNativeWorker` in `go/internal/workerstaging/worker_binary_binary_source.go`.


## Decision Log

- Decision: until Milestone 4, the refusal of a local Windows session sits at the start of provisioning, not in `LaunchRefusal`.
  Rationale: `LaunchRefusal` would change how about 30 TUI tests render a configured `localhost` on Windows, for a guard Milestone 4 removes. The cost: a session record is created first and then fails with the notice. Milestone 3 lifts the guard for its end-to-end test, behind the same switch.
  Date/Author: 2026-12-11, Milestone 1-2 agent and parent.

- Decision: Milestone 3 removes the provisioning refusal outright rather than gating it, and `localhost` stays unoffered on Windows until `LocalSessionsAvailable` flips in Milestone 4. After the flip `LocalSessionsAvailable` is true on every platform and can be deleted once Milestone 5 removes the skip helpers.
  Rationale: provisioning now works on Windows; the one switch still keeps the target out of users' hands until the end-to-end proof.
  Date/Author: 2026-12-11, Milestone 3 agent.

- Decision: local Windows staging uses the worker-upgrade track's content-addressed store and requires hard links, with no copy fallback.
  Rationale: one store for the Windows worker binary on both SSH and local hosts; a copy fallback would be a second path that hides the store not working.
  Date/Author: 2026-12-11, Milestone 3 agent.

- Decision: cleanup of a local Windows root retries `os.RemoveAll` only while Windows reports a file held by another process, reusing the SSH cleanup's bound (20 attempts, 250 ms apart). The bound is reused, not measured.
  Rationale: after `hel.exe worker stop` ends the job, a process the job held may still be closing a file; any other error fails at once.
  Date/Author: 2026-12-11, Milestone 3 agent.

- Decision: a local session on a Windows controller is a native Windows session, with the feature set a native Windows session over SSH has at the time, decided by the same gates.
  Rationale: one owner per fact. The SSH tracks (#1792 managed harnesses, #1795 checkpoint and suspend, #1796/#1798 Mjolnir tools, #1793 upgrade) are adding features to Windows sessions in parallel; if local sessions ask the same question ("is this session's host Windows?") through the same owner, they gain each feature as it lands, with no second set of gates to keep consistent.
  Date/Author: 2026-12-11, second session (owner's decision, plan by the parent).

- Decision: the question "what operating system does this session's host run?" gets one owner: a function of the locator (or template) and, for a local target, the controller's own `runtime.GOOS`. `HostOS()`, `SSHHostOS()` and `workerstaging.WindowsHost()` all ask it.
  Rationale: four predicates answer the same question today and all four are wrong for a local Windows session. AGENTS.md: two predicates for the same question are a bug even while they agree.
  Date/Author: 2026-12-11, parent.

- Decision: `core.HostRunsWorkers` is replaced by the questions it answers today, each with its own name: whether this controller offers a `localhost` target (yes on every platform now); whether the daemon can probe a profile on this machine (not on Windows until the worker's `discover-config` works there); whether a staged login may be a link (copy custody on Windows); whether doctor checks a native worker binary (yes on every platform now).
  Rationale: the constant does four jobs; only one of them changes meaning. Keeping one constant would either break profile probing and login custody on Windows or keep local sessions off.
  Date/Author: 2026-12-11, parent.

- Decision: on the controller's own machine, Windows control commands run as direct `hel.exe worker ...` argv (no `cmd.exe`, no PowerShell), and the work the SSH path does with PowerShell or `tar.exe` (staging, probes, exit record, cleanup) is done in Go or by a `hel.exe` subcommand.
  Rationale: the owner's no-PowerShell decision (`.agents/plans/windows-target-commands-without-powershell.md`); a local executor needs no remote shell at all; Go file operations fail visibly where a tool lookup would quietly depend on Git Bash being on PATH (the lesson of #1292 and #1297 in the parity plan).
  Date/Author: 2026-12-11, parent.

- Decision: whether this controller offers local sessions is one named fact, `core.LocalSessionsAvailable`, true on Linux and macOS and false on Windows until Milestone 4 turns it on. `core.Config.WithLocalTargets`, `mj new`'s refusal, setup, and the `skipLocalBareOnWindows` test helpers read it.
  Rationale: Milestones 1 to 3 build the pieces before a local Windows session can launch; offering `localhost` earlier would put a target in front of users that fails. One switch, flipped once with the end-to-end proof, keeps every surface consistent (one owner per fact).
  Date/Author: 2026-12-11, parent.

- Decision: a local Windows session runs in the selected checkout, as a native Windows session over SSH does; managed clones and worktrees are refused there with the #1791 wording until #1292 and #1791 land.
  Rationale: the SSH Windows sessions already refuse managed checkouts for the same reason (#1791), and the local managed-checkout code runs `mkdir`, `mv`, `rm`, `cp` and `sh` on the controller (#1292). Refusing keeps the user unstuck (the notice says to omit `create_managed_worktree`) without a second, half-ported checkout path.
  Date/Author: 2026-12-11, parent.


## Outcomes & Retrospective

(2026-12-11 09:05Z, handoff.) Milestones 1 and 2 are proven on Windows; Milestone 3 is pushed and its first Windows run (48750285513) was started at handoff; Milestone 4 is partly done (see Progress for the ordered remainder). The next agent starts by reading that run.


## Context and Orientation

The Go module is `go/` at the repository root; read `AGENTS.md` at the root first (git rules: commit to the current branch and push to `origin/master`, merge rather than rebase; testing rules: which tests to add, focused test commands, isolated `--instance` for any live daemon).

Terms used here. A "target template" is a configured place sessions run (`[targets.<id>]` in `config.toml`; Go types `core.TargetTemplate*` in `go/internal/core/config_targets.go`). `localhost` is the default local bare template, added by `core.Config.WithLocalTargets` (`go/internal/core/config.go`, around line 2705) only when `core.HostRunsWorkers`. A "locator" is the recorded placement of one session (`core.TargetLocator*`, flattened as `core.TargetsTargetLocator` in `go/internal/core/targets.go`); a local bare locator holds the session's worker root, a directory under the data layout's workers directory (`core.CurrentDataLayout().WorkerRoot(id)`, `go/internal/core/config_layout.go`, which on Windows is under `%LocalAppData%\mjolnir`). The worker root holds the staged worker binary (`hel`, `hel.exe` on Windows), its launch configuration (`launch.json`), ownership record and relay journal.

How a native Windows session over SSH works today (reuse most of it). The daemon stages `hel.exe` into a content store on the Windows host and links it into the worker root (`go/internal/workerstaging/worker_binary_windows_host.go`); it launches the worker with `hel.exe worker launch --root R --config R\launch.json` (`go/internal/targets/targets_windows_worker.go`), and `worker launch` (Windows only, `go/internal/workerbin/main_windows.go`) starts `worker run` detached through `core.SpawnDetachedWorkerWindows` (`go/internal/core/subprocess_windows.go`); the worker puts itself in a named kill-on-close job object. The daemon's relay connection is `hel.exe worker proxy --root R` over the command's stdio (`targets.relayProxyPlan`, `go/internal/targets/targets_recovery.go`); the proxy dials the worker's control endpoint, which on Windows is a loopback TCP listener with mutual HMAC authentication described by `R\control.sock` (`go/internal/core/local_sockets_windows.go`). Liveness, holder and stop are `hel.exe worker liveness|holder|stop` (stop terminates the named job: `go/internal/worker/worker_stop_windows.go`). The harness is launched "Ambient", from the host's PATH (`core.WindowsAmbientLaunch`, `go/internal/core/harness_runtime.go`), until #1792 brings managed installs. Several features are refused for Windows sessions by gates keyed on the host operating system (Mjolnir tools, mailboxes, project memory, GitHub token, checkpoint/suspend/move, upgrade, managed clones).

How a local bare session works on Unix today (replace its POSIX pieces). Provisioning and staging run `sh` scripts locally (`mkdir`, `cp`, `ln`, `sha256sum`, `uname`, `mv`; `go/internal/workerstaging/worker_binary_install.go`, `worker_binary_store.go`), the launch is `sh -c 'nohup <root>/hel worker run ... &'` (`go/internal/workerstaging/worker_binary_process.go`), probes and cleanup are `sh` scripts (`go/internal/targets/targets_worker_daemon.go`, `targets_cleanup.go`), and the relay is `<root>/hel worker proxy` as a local child over a Unix socket.

The pieces that must change, in dependency order (Milestones follow it):

1. The host operating system's owner and `HostRunsWorkers` (questions above).
2. Path rules: the store and cleanup refuse a local bare worker root that is not POSIX-absolute (`core/state.go` `targetLocatorValidate`, "local bare worker root must be an absolute safe path ending in the session id"; `core/targets_ssh.go` `VerifyLocator`, "refusing cleanup: invalid local bare worker root"), because `core.IsAbsolute` (`go/internal/core/target_path.go`) means "absolute on a target" and rejects `C:\...`. A local bare worker root is a path on this machine: `filepath.IsAbs`. The same holds for a local bare project directory (`ValidateBareProjectPath` with `core.SshHostOsPosix` in `go/internal/targets/targets_provision.go` and `go/internal/controller/controller.go`).
3. Worker binary: `WorkerBinaryRequirementLocalHost.Triple` must be `x86_64-pc-windows-msvc` (or aarch64) on Windows; `SelectNativeWorker` must find `mj-worker.exe`; the Windows release zip must carry `mj-worker.exe` (`scripts/package-release.sh`); the local platform probe must use GOOS/GOARCH instead of `uname`.
4. Local Windows staging, launch, relay, probe, stop: a "Windows command target" that is either the controller itself or an SSH host, replacing `workerstaging.WindowsHost()`'s SSH-only view.
5. Cleanup, destroy and recovery: Go `os.RemoveAll` with the retry the SSH PowerShell cleanup has (a Windows file being closed by a stopping process), after the worker's job is terminated (AGENTS.md: stop the owner first, remove files second).
6. Gates: every gate keyed on the host operating system now sees local Windows sessions through the owner of item 1; managed checkouts refused (#1791 wording); profile discovery stays a worker-only answer on Windows.
7. Tests: the 238 `skipLocalBareOnWindows` calls (helpers in `go/internal/controller/controller_tests_subagents_test.go`, `go/internal/daemon/daemon_tests_support_test.go`, `go/internal/targets/targets_tests_test.go`) are removed milestone by milestone, and the tests that exercise a local worker with POSIX stand-ins (`sh` scripts as `hel`) get Windows stand-ins (`core.InstallFakeCommand`, which runs on Windows through a launcher `.exe`, or the test binary itself).

Parallel tracks touch the same Windows worker code: `.agents/plans/windows-worker-managed-harnesses.md` (#1792), `windows-worker-suspend-resume-move.md` (#1795), `windows-worker-mjolnir-tools.md` (#1796, #1798), `windows-worker-upgrade.md` (#1793) and `windows-target-commands-without-powershell.md`. Before changing a file they own, read their Progress, merge `origin/master` often, and keep changes to shared Windows code additive.


## Plan of Work

Milestone 1, the host operating system's owner and path rules. In `go/internal/core`, add one function that answers which operating system a session's host runs, from a locator, a runtime settings record, or a template: `SshHostOsWindows` for an SSH bare target whose machine says so (as today), and for a local target (local bare) the controller's own operating system (`SshHostOsWindows` when `runtime.GOOS == "windows"`). Make `TargetsTargetLocator.HostOS()`, `TargetRuntimeSettings.HostOS()` and the templates' `SSHHostOS()` call it (rename `SSHHostOS` if its name now misleads; AGENTS.md: rename without aliases), and make `workerstaging.WindowsHost()` ask it. Replace `core.HostRunsWorkers` with the four named questions of the Decision Log and change each caller to the one it means; the first of them, `core.LocalSessionsAvailable`, stays false on Windows until Milestone 4. Make the local bare worker root and project directory checks use `filepath.IsAbs` for a local target. Acceptance: on Linux every existing test passes unchanged; on Windows the store accepts a session with a local bare locator under the workers directory, `core.Config.WithLocalTargets` adds `localhost` exactly when `LocalSessionsAvailable` (so not yet on Windows), and a test that records such a session and reads it back passes in the Windows lane. Nothing launches yet: provisioning a local Windows session must refuse with a sentence that says local Windows sessions are being enabled and which target to use meanwhile, never fall into a POSIX script.

Milestone 2, the worker binary. Make `WorkerBinaryRequirementLocalHost` name the Windows triple on Windows, `SelectNativeWorker` look for `mj-worker.exe` (and the development layout `go/bin/mj-worker.exe` beside a development `mj.exe`), and the local platform answer come from GOOS/GOARCH. Add `mj-worker.exe` to the Windows release archive (`scripts/package-release.sh`, and the release workflow's packaging step), keeping the Linux musl worker beside it for containers. Acceptance: a Windows build resolves its own native worker for a local target and the Linux musl worker for a container target; a test of the selection runs in the Windows lane; the release packaging test lists both workers.

Milestone 3, stage, launch, connect, probe and stop locally. Introduce the Windows command target (local or SSH) in `go/internal/workerstaging` and `go/internal/targets`. For the local case: stage the worker binary and the JSON files with Go file operations (content-addressed store with a hard link or copy, digest checked in Go), launch with the direct argv `R\hel.exe worker launch --root R --config R\launch.json`, connect the relay with `R\hel.exe worker proxy --root R` as a local child (the same stream the SSH path uses, minus `ssh`), and run liveness, holder and stop as direct `hel.exe worker ...` argv. Probe the worker root and read its exit record in Go. Launch configuration and harness: the Ambient policy and `core.WindowsAmbientLaunch` follow from Milestone 1's owner; `PreflightHarness` must not run `sh -lc` for a Windows host. Acceptance: an end-to-end test in `go/cmd/mj` (which holds the tests that run real binaries) starts a real daemon in an isolated instance on the Windows runner, creates a local session with a stand-in harness (an ACP stand-in the existing worker tests use), sees it reach running, sends one prompt, and destroys it; it passes in the Windows lane and does not run on Linux only.

Milestone 4, cleanup, destroy, recovery, gates and surfaces. Cleanup, relay-state clear, worker reset and borrowed-child cleanup for a local Windows worker root become Go `os.RemoveAll` with a bounded retry for files a stopping process is still closing, after `hel.exe worker stop` has ended the job. Recovery after a daemon restart reattaches to a running local Windows worker through the same liveness and proxy commands. The managed-checkout refusal for Windows targets (#1791) fires for local Windows too (Milestone 1 makes it see the target). `mj new` stops refusing `localhost` on Windows (`refuseUnknownTarget` in `go/internal/cli/api_commands.go`), setup and machine detection offer `localhost` on Windows (`go/internal/setup/setup.go`, `go/internal/daemon/daemon_machine.go`), doctor checks the native worker binary on Windows (`go/internal/setup/doctor.go`). Any new interface text is translated into every catalog in the same commit (AGENTS.md, Interface text). Acceptance: the end-to-end test of Milestone 3 also restarts the daemon mid-session and the session comes back; destroy leaves no worker root and no process; the managed-checkout refusal shows its notice.

Milestone 5, the local bare tests. Remove the `skipLocalBareOnWindows` calls family by family (controller lifecycle, provisioning, network Git, recovery scan, subagents, daemon fenced Move, suspend, park, targets cleanup), run each family isolated on Windows, and fix what fails: a product defect at its root, a fixture that assumes Unix with the shell and path helpers the parity plan built (`core.POSIXShell`, `core.POSIXShellPath`, `core.InstallFakeCommand`), and a stand-in `hel` that is a shell script with a Windows stand-in. A test whose subject Windows sessions still lack (checkpoint, suspend and Move until #1795; managed checkouts until #1292/#1791; Mjolnir tools until #1796/#1798) skips naming that issue. When none remain, delete the three `skipLocalBareOnWindows` helpers. Acceptance: isolated Windows runs of internal/controller, internal/daemon and internal/targets show no `#1291` skip.

Milestone 6, proof and documentation. Run the end-to-end check on a real Windows computer with a real harness (Claude Code or Codex on PATH), in an isolated instance. Update the user documentation that says a Windows controller runs no local sessions (`docs/`, and the note `.agents/plans/windows-release-bundle.md` cites) and close #1291 with the evidence.


## Concrete Steps

Work from the repository root unless a step says `go/`. Validate every change on Linux first: focused tests (`go/scripts/go-dev test ./internal/<pkg> -run '<names>' -count=1 -v`, confirming the filter matched), `gofmt -l`, `go vet` for linux, `GOOS=windows` and `GOOS=darwin`, `golangci-lint run` on touched packages, and `go/scripts/go-dev test ./internal/logfmt -count=1` before pushing anything the worker links. Linux and macOS behaviour must not change: local bare on Unix keeps every POSIX path it has.

Prove each milestone on Windows with an isolated lane run of the touched packages:

    gh workflow run go-windows.yml --ref master -f commit=$(git rev-parse HEAD) -f isolate="./internal/core ./internal/targets"
    gh run list --workflow go-windows.yml --limit 5
    gh run view <run id> --log --job <job id>      # strip the two tab-separated fields and the 29-character timestamp

Runs queue one at a time; batch fixes. The isolated mode lists every skipped test with its reason (`go/scripts/test-isolated.sh`).


## Validation and Acceptance

The plan is complete when: a Windows build offers `localhost`, `mj new --target localhost --project-directory C:\...` starts a native Windows session that answers a prompt and survives a daemon restart, and `mj destroy` removes it with no process or worker root left; the Windows lane runs the former `#1291` tests with no `#1291` skip; Linux and macOS lanes are unchanged; and #1291 is closed with the run ids.


## Idempotence and Recovery

Each milestone is code plus CI runs and can be repeated. Live checks use isolated instances (`mj --instance <name>`), never the default instance; a broken test session is removed with `mj --instance <name> destroy <id>`. Never delete a worker root by hand while its worker runs: stop the worker first (`hel.exe worker stop --root R`).


## Artifacts and Notes

(Windows run ids per milestone go here.)


## Interfaces and Dependencies

No new libraries. Windows system calls come from `golang.org/x/sys/windows`. Keep platform code in `_windows.go` and `_unix.go` files beside the shared code. At the end of Milestone 1 the host operating system has one owner in `go/internal/core` (a function taking a locator, runtime settings or template), and `core.HostRunsWorkers` no longer exists.

Revision note (2026-12-11 09:05Z, parent): Milestone 3 recorded from its agent's report (pushed, Windows run started at handoff); Milestone 4's done and remaining parts listed in order; Milestone 3's surprises and decisions recorded; Outcomes written for the handoff.

Revision note (2026-12-11 06:10Z, parent): Milestones 1 and 2 done; decisions and discoveries from their agent recorded; Milestone 1's acceptance text aligned with the `LocalSessionsAvailable` decision.

Revision note (2026-12-11, parent): first version, from the owner's decision and a reconnaissance of the native Windows SSH worker and the Unix local bare path.
