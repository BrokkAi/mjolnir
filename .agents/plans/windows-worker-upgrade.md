# Upgrade an idle Windows worker in the background, as POSIX workers are

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It implements GitHub issue #1793.


## Purpose / Big Picture

Mjolnir's daemon replaces a session's worker with the daemon's own build when the worker is idle, so that after the user installs a new release every session moves to the new worker without being destroyed or restarted by hand. Sessions on a Windows computer reached over SSH (an SSH target with `os = "windows"`) are skipped: their worker stays on whatever build started it, forever.

After this plan, an idle Windows worker is replaced in the background exactly like a POSIX one: the daemon uploads the new worker, prepares the managed harness, swaps the worker in while no turn is running, and reconnects; a busy worker or one with a live terminal shell is left alone until it becomes idle. To see it working: start a Windows session with an older build, let it go idle, start the daemon of a newer build, and watch the session's worker process ID and build identity change while the conversation and checkout stay intact.


## Progress

- [x] (2026-12-10 22:30Z) Reconnaissance (report: `.mj/agents/dc1610af6c8272441fd72818fd25d790/recon.md`, not checked in) and the parent's probe of running-executable replacement on `minastirith`; plan written.
- [x] (2026-12-10 23:40Z) Plan revised after review by the MJ Advisor session (findings in `.mj/agents/1e8ff0be769e597877cdebe4179a8156/findings.md` of that session's clone).
- [ ] Milestone 1: the Windows promotion and store-collection functions, with a native Windows test proving atomic replacement of `<root>\hel.exe` while the old worker runs, collection that leaves a running image alone, and the store lock. The `go-windows.yml` lane must run this test green on `windows-latest`.
- [ ] Milestone 2: Windows forms of every target-side step of staging, sweep, cleanup, promotion, configuration refresh, recovery digest and prompt-discard repair; a Windows compatibility test for stopping an older worker. Tell the managed-harness implementer when this is on `master`.
- [ ] Milestone 3: remove the daemon's Windows skip, after the managed-harness track's Milestone 4 is on `master`; live proof on `minastirith`, including deferral while busy or with a live shell, recovery after interruption, and the store race on a separate Windows host.

- [ ] (2026-12-10) Milestone 1 in progress: native promotion, prepared-link pinning, collection and store-lock tests passed on minastirith; CI lane pending. A copy-based promotion failed the hard-link assertion before the staging-pin revision. Review found the link-count metadata handle could block promotion and did not support long paths; it now shares deletion and uses an extended-length path. Native tests cover both cases.


## Surprises & Discoveries

- Observation: Windows lets a file name that refers to a running executable be replaced by rename, atomically, only when that executable file has another hard link. With a single name, replacing, overwriting and deleting all fail; renaming the running file aside works.
  Evidence (parent's probe on `minastirith`, Windows 11 build 26300, 2026-12-10; a copy of `PING.EXE` kept running while each operation was tried on a fresh copy):

    [plain] DeleteFile run.exe -> err
    [plain] Copy-Item overwrite run.exe -> "being used by another process"
    [plain] MoveFileEx(REPLACE) new->run.exe -> err
    [plain] POSIX rename-over new->run.exe -> err 5
    [plain] MoveFile run.exe->old.exe -> ok; then DeleteFile old.exe while running -> err
    [hardlinked] DeleteFile run.exe -> ok
    [hardlinked] Copy-Item overwrite run.exe -> "being used by another process"
    [hardlinked] MoveFileEx(REPLACE) new->run.exe -> ok
    [hardlinked] POSIX rename-over new->run.exe -> ok
    alive after tests: 10 of 10

  Go's `os.Rename` on Windows is `MoveFileEx` with `MOVEFILE_REPLACE_EXISTING`: in the Go 1.27.4 toolchain, `src/os/file_windows.go` `rename` calls `windows.Rename`, which is `MoveFileEx(from, to, MOVEFILE_REPLACE_EXISTING)` (`src/internal/syscall/windows/syscall_windows.go:366`). The probe ran on an Insider build, so Milestone 1's native test must also pass on the CI lane's `windows-latest`.
- Observation: nothing collects old worker builds from a Windows store today (`go/internal/workerstaging/worker_binary_windows_host.go:23`). POSIX collection is opportunistic and removes an entry only when it is older than 24 hours and has one link left (`go/internal/workerstaging/worker_binary_store.go:266-285`).
- Observation: the target-side digest lock covers publication into the store only (`worker_binary_windows_host.go:233-243`), not linking the entry to a worker root (`:104-105`, `:137-142`), and the in-process `StoreGateFor` (`worker_binary_store.go:90-118`) is per daemon data directory, so it does not cover other daemon instances using the same Windows host.


## Decision Log

- Decision: Windows uses the existing restart state machine in `go/internal/controller/controller_worker_restart.go` unchanged in shape: atomic idle admission, durable restart intent, promotion while the old worker runs, stop, configuration refresh, launch, reconnect. Only the target-side file operations get Windows forms.
  Rationale: `AGENTS.md` requires one owner per fact and one mechanism per job; a second Windows-only orchestration would duplicate the crash-recovery reasoning that the restart intent already carries.
  Date/Author: 2026-12-10, parent session.
- Decision: staging creates a private hard link to the new content-addressed store file (`.local\share\hel\worker-binaries\<sha256>\hel.exe`) beside the root executable under the store lock. Promotion renames it over `<worker-root>\hel.exe` with `os.Rename`. When the root already links the new entry, promotion succeeds without changing anything (POSIX does the same, `worker_binary_upgrade.go:247-253`). The root executable must always be a hard link to a store file: replace the copy fallback in `worker_binary_windows_host.go` (around 84-146) with a visible failure whose message says the session was started by an earlier development build and must be destroyed and recreated.
  Rationale: the probe shows the rename is atomic and works while the old worker runs only because the store keeps a second link to the running image; a copied root is the image's only name and cannot be replaced. Commit 0b18694f6, which added the fallback, gives no reason for it, and no Windows worker has been released, so only test sessions can have copied roots (`AGENTS.md`: no narrow fallbacks).
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: after promotion, the old worker is stopped by running the newly promoted `<worker-root>\hel.exe worker stop ...`, as on POSIX, where the installed control executable after promotion is the new one.
  Rationale: Windows `worker stop` terminates the worker's named Job Object, whose name it derives from the startup record's process ID and birth time (`go/internal/worker/worker_stop_windows.go:45-98`); any build can do that while the record format and naming stay the same. Milestone 2 adds the Windows compatibility test `AGENTS.md` requires (stop, liveness and holder of an older worker).
  Date/Author: 2026-12-10, parent session.
- Decision: which program runs each target-side step on a Windows target. The stale-staging sweep (it runs before the upload, `worker_binary_upgrade.go:224` before `:240`), the cleanup after a failed or partial upload (`:171-177`, `:228-242`) and the recovery comparison of the installed digest (`:180-202`, `:638-679`) use the existing PowerShell builder with an encoded command (`go/internal/core/targets_windows_ssh.go`), because no new executable is guaranteed to be present then; each script checks every error explicitly and needs no standard input. Rewriting `launch.json` and other private configuration files uses the existing `tar.exe` staging that first launch already uses for private files, because their content can exceed `cmd.exe`'s 8,191-character limit. Publishing into the store, linking to the root, promotion and store collection run as subcommands of the new staged executable, started directly with the Windows direct-command builder.
  Rationale: the reviewer showed that "every step runs in the new executable" did not match the sequence; this assignment gives each step a program that exists when the step runs. Store mutations run in Go so they can share one lock and get exact Windows semantics, which Milestone 1 tests natively.
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: one target-side lock serializes all store mutations: a `LockFileEx` lock on `worker-binaries\.lock`, held by the publish-and-link subcommand and by the collection subcommand. The first-launch staging path is changed to call the same publish-and-link subcommand after `tar.exe` extracts the executable, so every link to a store entry is made under the lock.
  Rationale: without it, collection can see a link count of one, another session or daemon instance can link the entry to its root, and collection then deletes the store name, leaving that root as the image's only link, which promotion refuses. POSIX tolerates this race by republishing; Windows cannot.
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: store collection on Windows follows the POSIX rule (an entry older than 24 hours whose file has one link left is removed) and runs opportunistically during staging, under the store lock. A deletion that fails because the file is in use means "still in use, keep it". Collection never stops a process.
  Rationale: the probe shows that deleting the last link of a running executable fails; that failure is the operating system's own proof the image is in use.
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: profile-content prewarm (`go/internal/workerstaging/worker_binary_prewarm.go:39-51`) stays excluded on Windows. It concerns a shared profile store that Windows does not have, not the worker executable, and upgrade does not depend on it.
  Date/Author: 2026-12-10, parent session.

- Decision: stage a private hard link under the store lock before idle admission; promote by renaming that link over the root without consulting the store. Sweep stale prepared links. This pins the image throughout a potentially long wait. A root already linked to the prepared image is a no-op.
- Decision: guard the Windows control contract with a checked-in CI golden including startup-record fields and job naming; retain the older executable as a one-time live test.
- Decision: age entries by changing file times for the two-daemon race, and verify the extracted worker digest before running it on first launch.
  Date/Author: 2026-12-10, parent after advisor review.
- Decision: add `go/internal/core/extended_path_windows.go` for raw Win32 calls, so link counting handles paths beyond MAX_PATH. This file is unowned by the other tracks.


## Outcomes & Retrospective

None yet.


## Context and Orientation

Read `AGENTS.md` at the repository root first, especially "Control plane and data plane" (worker replacement must wait for an idle worker, reserve it only after atomic idle admission, and prepare downloads before taking its control connection) and the testing rules.

Mjolnir's daemon (`go/internal/daemon`, `go/internal/controller`) owns session records. Each session's worker (`mj-worker`, package `go/internal/worker`) runs on the target and holds the agent's turn. On a Windows target the worker executable is named `hel.exe`. It is uploaded once per build into a content-addressed store, `%USERPROFILE%\.local\share\hel\worker-binaries\<sha256>\hel.exe`, and hard-linked (or, today, sometimes copied) to `<worker-root>\hel.exe`, where the worker root is the session's directory under `.local\share\hel\workers\` (`go/internal/workerstaging/worker_binary_windows_host.go`; `go/internal/core/targets.go:5175-5184`). The worker is launched detached as `hel.exe worker launch` (`go/internal/targets/targets_windows_worker.go:49-82`) inside a named Windows Job Object (a kernel object grouping a process tree so it can be terminated as a whole) and stopped synchronously by terminating that job (`go/internal/worker/worker_stop_windows.go`). The daemon runs a Windows worker's control commands `stop`, `liveness` and `holder` by starting the installed root executable directly (`IntoLocatorCommand`, `go/internal/targets/targets_worker_daemon.go:163-178`). A composed POSIX script cannot run on a Windows target: `core/targets_windows_ssh.go` refuses generic POSIX command builders for Windows targets (it classifies builder kinds, not programs, so a new worker subcommand needs no change there), and `ControlScript.MapScript` (`targets_worker_daemon.go:157-160`) drops a control command's Windows form when it composes a script, so never compose scripts for a Windows target.

The worker's subcommands are declared and dispatched in `go/internal/workerbin/cli.go` (declarations, for example near lines 521 and 691) and `go/internal/workerbin/main.go` (dispatch, near 64, 450 and 830). New subcommands go there.

The daemon's upgrade coordinator is `go/internal/daemon/worker_upgrade.go`. It serializes observations, shares a per-session recovery gate, retries with backoff (around lines 154-160, 234-246, 282-321) and skips every Windows session at lines 204 and 225-233. The swap itself is `go/internal/controller/controller_worker_restart.go`: it chooses the build, prepares the managed harness and the private worker binary without holding the worker connection (around 427-476), takes draining-aware swap admission before the actor's idle reservation (543-574), verifies the barrier and build (575-609), records a durable restart intent (611-620), promotes the prepared executable while the old worker still runs (622-637), stops the old worker (638), refreshes the launch configuration (642-645), launches (646), then releases handoff admission and reconnects (649-675). The restart intent and recovery settle a crash at any point; nothing about it lives only in daemon memory. A repair step that discards queued prompts builds `root + "/hel"` through the generic command builder (`controller_worker_restart.go:1122-1144`). Target-side preparation is `go/internal/workerstaging/worker_binary_upgrade.go`: private staging, stale sweep, cleanup and promotion (around 140-160, 214-276, 604-633), and recovery's `launch.json` and digest scripts (593-631, 638-651), use `sh`, `rm`, `mv`, `cat`, `sha256sum` and `/hel` paths. `worker_binary_store.go:58-61` converts target paths and `:360-365` renames `hel` to `hel.exe` for Windows. The managed-harness preparation skips at `worker_binary_upgrade.go:303-307` and `:479-483`, and the free-space probe they lead to, belong to the managed-harness track.

A live terminal shell in the worker already blocks automatic replacement through an atomic reservation (`go/internal/worker/session_terminal_admission_test.go`); that is cross-platform and needs no change. Windows `worker stop` terminates the job immediately (graceful stop is issue #1789); replacement happens only when the worker is idle, when its relay journal is durable.

The tests that guard stopping older workers exclude Windows today: `go/cmd/mj-worker/worker_stop_test.go` (build constraint at line 5) and `go/internal/workerstaging/worker_binary_tests_unix_test.go`.

The Windows test computer is `jbell@minastirith.lan` (Windows 11 x64, OpenSSH 9.5 with `cmd.exe` as default shell, Git for Windows, no Go). Windows facts are in `.agents/plans/native-windows-worker-mvp.md`. A second Windows host (an EC2 Windows Server instance) is available on request from the parent for the store-race test, which must not run in a store other tracks are using.


## Parallel work and file ownership

This plan is one of four carried out at the same time by different implementers, each in its own Git worktree: `.agents/plans/windows-worker-suspend-resume-move.md` (#1795), `.agents/plans/windows-worker-mjolnir-tools.md` (#1798 and #1796), `.agents/plans/windows-worker-managed-harnesses.md` (#1792), and this plan (#1793).

This plan owns `go/internal/daemon/worker_upgrade.go`, `go/internal/controller/controller_worker_restart.go`, `go/internal/workerstaging/worker_binary_upgrade.go` except the two managed-preparation skips, `go/internal/workerstaging/worker_binary_windows_host.go`, `go/internal/workerstaging/worker_binary_store.go`, and `IntoLocatorCommand` with the staging commands in `go/internal/targets/targets_worker_daemon.go` (the suspend/resume track owns that file's relay-clearing and root-reset code around lines 413 and 500). `go/internal/workerbin/cli.go` and `main.go` are shared with the suspend/resume track: add only your own subcommand declarations and dispatch entries. Do not edit the Windows notice in `go/internal/controller/controller_worktree.go`; the tools track owns it.

Ordering with the managed-harness track: your Milestone 2 must reach `master` first; then that track un-stubs `PrepareManagedHarness` on Windows, removes the two skips and adds a Windows free-space probe (its Milestone 4), using the function you provide that builds a Windows target command running a worker subcommand; then your Milestone 3 removes the daemon skip. Removing the daemon skip earlier would stop the old worker and leave the new one to download the harness cold at startup, so a failed download would leave the session down, which `AGENTS.md` forbids. Ask the parent for the managed-harness implementer's session ID and send it the function name when Milestone 2 lands. Your Milestone 3 live run is the joint acceptance for both tracks.

Merge conflicts in shared files are resolved by whoever pushes second.


## Plan of Work

Milestone 1 writes and proves the store primitives under real Windows file semantics. In `go/internal/workerstaging`, write the Windows promotion function (rename the prepared hard link over `<root>\hel.exe`; succeed without change when the root already links the entry; fail visibly when the root is not a hard link to a store entry), the collection function (under the store lock, remove entries older than 24 hours with one link, treating "in use" as keep) and the store lock (`LockFileEx` on `worker-binaries\.lock`; the repository already has Windows file-lock helpers in `go/internal/core/file_lock_windows.go` and `go/internal/harnessinstall/harness_install_windows.go`). Make the age check take a clock so a test can control it. Add a Windows-only test file (for example `worker_binary_windows_promotion_test.go` with `//go:build windows`). Give the package's test binary a helper-process mode: a `TestMain` that, when an environment variable is set, sleeps until killed instead of running tests. The test copies the test binary into a temporary store, hard-links it as `<root>\hel.exe`, starts it from the root name in helper mode, stages a second entry, promotes, and checks that the process is still alive, that the root has the new content, that the old entry is untouched, that collection keeps the old entry while the process runs and removes it after the process exits (with the clock past 24 hours), and that promotion refuses a copied root with the destroy-and-recreate message. Add a second test in which two goroutines repeatedly publish-and-link and collect the same entry under the lock and the root never ends up as the only link. These are "tricky condition" tests (atomicity, concurrency, file semantics), which `AGENTS.md` allows. Push Milestone 1 and dispatch the native lane so the test runs on `windows-latest`.

Milestone 2 gives every target-side step a Windows form, following the Decision Log's assignment of programs. Add worker subcommands in `go/internal/workerbin/cli.go` and `main.go` for publish-and-link, promote and collect, calling the Milestone 1 functions. Change the first-launch staging in `worker_binary_windows_host.go` to call publish-and-link after `tar.exe` extracts the executable, and remove the copy fallback. In `worker_binary_upgrade.go`, build the Windows commands for the sweep, failed-upload cleanup and digest comparison with the PowerShell encoded-command builder, the configuration rewrite with the `tar.exe` private-file staging, and promotion with the direct-command builder running the new store entry. Fix the prompt-discard repair in `controller_worker_restart.go:1122-1144` to run `hel.exe` with Windows paths. Use the target-path helpers in `go/internal/core/target_path.go` for every Windows path, never the controller's `path/filepath`. Make `IntoLocatorCommand` and recovery use `hel.exe` and Windows paths. Extend `go/internal/targets/targets_windows_worker_test.go` where it asserts the commands a Windows target receives. Add the Windows compatibility test: build the worker from the commit before your first change as the "older" worker, start it on Windows in a temporary root, and check that the new build's `stop`, `liveness` and `holder` handling works against it without staging anything new (model it on the Unix guards named in Context and Orientation; it may live in `go/cmd/mj-worker` as a Windows-only test that receives the older executable's path through an environment variable, skipping with a clear message when the variable is absent, and the plan's live run must supply it at least once). Provide the function that builds a Windows target command running a worker subcommand, and send its name to the managed-harness implementer when this milestone is on `master`.

Milestone 3 turns it on and proves it live, after the managed-harness track's Milestone 4 is on `master` and the Milestone 1 test has passed on the CI lane. Remove the Windows skip in `go/internal/daemon/worker_upgrade.go` (lines 204 and 225-233). Then run the live scenarios in Validation. For interruption, use the test hooks the POSIX restart tests use (`go/internal/controller/controller_worker_restart_test.go`) if they can reach a remote worker; otherwise stop the daemon at the phase boundary and confirm the next daemon's recovery settles the restart intent. Run the store-race scenario on the second Windows host from the parent.


## Concrete Steps

Work in your own worktree, created once from the repository root (no new branch; a detached worktree):

    cd /home/jonathan/Projects/mjolnir/.mj/clones/68dca3b00a2dc2768c9e8bf23a9c0eff
    git fetch origin
    git worktree add --detach .mj/worktrees/win-upgrade origin/master
    cd .mj/worktrees/win-upgrade

Run every `ssh`, `scp`, `curl`, `gh` and `go test` command outside the restricted sandbox (with escalated permissions). If you cannot escalate, stop and report that to the parent.

Fast checks on Linux, from `go/`:

    scripts/go-dev build ./...
    scripts/go-dev test ./internal/workerstaging ./internal/daemon ./internal/controller -run '<filter>' -count=1
    scripts/go-dev vet ./internal/workerstaging ./internal/daemon ./internal/controller ./internal/targets ./internal/workerbin
    GOOS=windows go vet ./internal/workerstaging ./internal/daemon ./internal/controller ./internal/targets ./internal/worker ./internal/workerbin ./cmd/mj-worker
    GOOS=darwin go vet ./internal/workerstaging ./internal/daemon ./internal/controller ./internal/targets ./internal/workerbin
    gofmt -l internal/ cmd/
    mise exec -- golangci-lint run ./...

Native Windows tests (no Go on `minastirith`): from `go/`,

    GOOS=windows GOARCH=amd64 go test -c -o bin/wintest/workerstaging.test.exe ./internal/workerstaging
    ssh jbell@minastirith.lan "mkdir %TEMP%\mj-win-upgrade-1"
    scp bin/wintest/workerstaging.test.exe jbell@minastirith.lan:AppData/Local/Temp/mj-win-upgrade-1/
    ssh jbell@minastirith.lan "cd /d %TEMP%\mj-win-upgrade-1 && workerstaging.test.exe -test.run \"Promotion|Collection|StoreLock\" -test.v -test.count=1"

Copy the package's `testdata` directory too if the tests read it. Check that the filter ran tests. Delete the scratch directory afterward. `cmd.exe` limits a command line to 8,191 characters; copy long scripts as files.

Two builds for the live test: the "old" build is the commit before your first change, the "new" build is your worktree. For each, in its own worktree:

    cd go
    scripts/build.sh
    GOOS=windows GOARCH=amd64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT="$PWD/bin/windows" scripts/build.sh
    cp bin/windows/mj-worker.exe bin/mj-worker-x86_64-pc-windows-msvc.exe

(the daemon looks for `mj-worker-<triple>.exe` beside `mj`; `go/internal/workerstaging/worker_binary_binary_source.go:163-170`). Use an isolated instance named `win-upgrade` for every live command, with the session shell's overrides cleared:

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID <build>/go/bin/mj --instance win-upgrade ...

Add a bare SSH target for `jbell@minastirith.lan` with `os = "windows"` to that instance's `config.toml` (keys in `go/internal/core/config_targets.go`; `.agents/plans/native-windows-worker-mvp.md` Milestone 4 shows the target used before). The live run needs a real harness on Windows, which exists once the managed-harness track's Milestone 2 is on `master`; build the "old" build from a commit that includes it. Do not install any harness or bridge on `minastirith`'s `PATH`. Stop the instance's daemon when done and confirm its process exited.

Other tracks use `minastirith` at the same time with their own instance names. The worker store under `%USERPROFILE%\.local\share\hel` is shared; never delete anything there by hand, and run collection against `minastirith`'s shared store only with the 24-hour rule in force.

Commit each milestone in the worktree when its checks pass, then call `request_review` for the worktree root. Fix findings you agree are real. If you believe a finding should be declined, send the parent your reason and wait for its decision before calling `override_review`. After a clean review, push with `git push origin HEAD:master`. If the push is rejected, run `git fetch origin && git merge origin/master`. A merge without conflicts may be pushed after you rebuild and rerun your focused tests; a merge in which you resolved conflicts or edited anything needs `request_review` again before the push hook accepts it. Never rebase and never skip hooks. After a push that changes Windows code, dispatch the native lane: `gh workflow run go-windows.yml --ref master -f isolate="./internal/workerstaging ./internal/daemon ./cmd/mj-worker"`. If three review rounds in a row are not clean, stop and report to the parent; do not request a fourth. Update this plan's living sections in the same commits as the work they describe.

Interface text: refusal and notice strings the daemon writes stay plain English strings for now (daemon-written text is not yet translated; `.agents/plans/interface-languages.md` Milestone 6). Anything you add to the TUI, CLI or web viewer must use `l10n` as `AGENTS.md` "Interface text" describes, with every catalog filled in the same commit.


## Validation and Acceptance

Milestone 1 is accepted when the promotion, collection and lock tests pass natively on `minastirith` and on the `go-windows.yml` lane (`windows-latest`), and the promotion test fails if promotion copies instead of linking (try it once by hand, then restore the code).

Milestone 2 is accepted when the Windows command tests in `go/internal/targets` and `go/internal/workerstaging` pass on Linux and natively on Windows, the Windows compatibility test passes against an older worker on `minastirith`, and every hit of `rg -n '"/hel"|"sh"|sha256sum' go/internal/workerstaging/worker_binary_upgrade.go go/internal/controller/controller_worker_restart.go` is shown to be unreachable for a Windows target.

Milestone 3 is accepted with these live runs. Start the old build's daemon in `win-upgrade`, create a Windows session in a scratch Git repository on `minastirith`, send one prompt, and note the worker's process ID and build (`mj --instance win-upgrade show <session>` or the daemon log). Start a long-running turn and open the session's terminal shell. Stop the old daemon and start the new build's daemon. Observe that the upgrade waits and the daemon log names the reason (busy turn, then live shell). End the turn and close the shell. Observe exactly one replacement: the managed harness prepared before the old worker stopped, a new process ID, the new build identity, the conversation intact (send "Reply with the word UPGRADED-OK" and see it), the checkout unchanged, and no leftover old worker process (`tasklist /fi "imagename eq hel.exe"` lists only the new PID for that session). Repeat with the daemon stopped right after promotion and right after the old worker's stop, and confirm the next daemon settles the restart and the session works. Confirm that a second new session uses the uploaded build without uploading again. On the second Windows host, run two isolated daemon instances against the same Windows account, upgrade and create sessions in both at the same time while collection runs (with the clock rule shortened through the test hook or by aging entries), and confirm no worker root is left as the only link of its image and no session fails to upgrade.


## Idempotence and Recovery

Every promotion step is a rename or link that can be retried; the restart intent records which phase finished. If a live test leaves a session broken, destroy it with `mj --instance win-upgrade destroy <id>`. Never delete files in the shared store by hand. Stop the isolated daemons at the end, and tell the parent when you no longer need the second Windows host so it can be destroyed.


## Artifacts and Notes

Record here the promotion test output from `minastirith` and from the CI lane, and short transcripts of the live upgrade, including the daemon log lines that name a deferral reason.


## Interfaces and Dependencies

At the end of this plan `go/internal/daemon/worker_upgrade.go` no longer skips Windows sessions, a Windows root executable is always a hard link to a store entry made under the store lock, the worker has subcommands for publish-and-link, promotion and collection, and a Windows test guards stopping an older worker. Provide the managed-harness track with the function that builds a Windows target command running a worker subcommand. No new Go package is created.


Revision note (2026-12-10, first version): written by the parent session from the Track D reconnaissance and the parent's probe of running-executable replacement.

Revision note (2026-12-10, second version): folded in the MJ Advisor review. Stated the order with the managed-harness track; assigned a program to each target-side step (PowerShell for the sweep, failed-upload cleanup and digest; `tar.exe` staging for configuration files; the new executable for store mutations); added one target-side store lock and the collection rule; moved the promotion function into Milestone 1 with a helper-process mode and a CI-lane run; added the Windows compatibility test for stopping an older worker; listed the prompt-discard repair and recovery scripts; defined promotion when the root already links the entry and the copy-fallback message; named `go/internal/workerbin` for subcommands; corrected the allowlist wording and noted `MapScript`; removed the fake-harness option; moved the store-race test to a separate Windows host; added the darwin vet and lint checks, the re-review rule for conflict merges, and the interface-text rule.
