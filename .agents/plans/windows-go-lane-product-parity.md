# Make the Windows Go lane prove the product, not the fixtures

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

Mjolnir's Go build runs on Windows as a controller (the `mj` CLI and its daemon) and, for native Windows sessions, as a worker (`mj-worker`). On 2026-12-10 every Go package's tests were made to pass on a Windows host, and the Windows CI lane now runs the whole module. Some of those passes were earned by fixing the product; some were earned by skipping a test on Windows or by pinning a fixture around a product weakness. This plan finishes the job: every remaining Windows skip either names a feature Windows genuinely does not have yet (with its tracking issue), or is removed because the product now does the work on Windows and the test proves it.

The guiding rule, given by the repository owner, is: a test that skips on Windows because the feature works differently there is a defect in the product or the test, not an acceptable skip. "Differently" means find the Windows way to do it. Example from this work: cancelling a command killed only its leader process on Windows, so a test fixture made its stand-in exit with its launcher; the owner rejected that, and the product now kills the whole process tree with a Windows job object, which is what a Unix process group does.

After this plan, someone can dispatch the Windows lane on master and see it green, and can list every test that skips on Windows and find, beside each skip, the issue for the missing feature.


## Progress

- [x] (2026-12-10 18:40Z) Every Go package runs on the Windows lane; the exclusion list `NOT_ON_WINDOWS` was removed from `.github/workflows/go-windows.yml` (commit d8cb3ead8). Packages taken through, with the commits that fixed product defects: internal/worker (f8cc650b9, 38e91bf81, 34904f8b2, 4397c115f), internal/brokksessionwiki, internal/sessionwiki, internal/mjimport (697ad8946, e009f9130), internal/sessionruntime (0f58241f5), internal/store, internal/cli, internal/client, internal/harnessinstall, internal/buildcache (b6cd4d720, 682ab65ad), internal/controller, internal/daemon (9bbc25676, bb41ef122, 435618dda, cf736e3d2), internal/checkpoint (441b93fc9, c25c1f5d2, be6d09b80, 4e8920373).
- [x] (2026-12-10) A cancelled target command kills its whole process tree on Windows, and its output reads take deadlines (b95e4cd11; part of issue #1296).
- [x] (2026-12-10) A `!` user shell command runs in Windows PowerShell inside a job object (4397c115f; issue #1940, closed).
- [x] (2026-12-10) Project paths are respelled to their on-disk case on Windows in the session index (985d8b814).
- [x] (2026-12-10) 36 of 38 controller and daemon tests that skipped as "local bare fixture" now run on Windows on a container placement (bb41ef122, 435618dda).
- [x] Issue #1942, checkpoint restore fidelity on Windows: the code was completed by a background agent on 2026-12-10 and pushed (byte-exact restore of dirty files 3926725a4, long paths 7c85ce6dc, bracketed submodule paths 521cc1e44, one-separator message 52ddf25d7, scratch objects outside the repository d2296a059, platform home for the home-relative path test 8ca66c757, fewer Git processes per capture 5c09c1c92 and 0b8defbee). The Antigravity workspace URI item stays open (Decision Log).
- [x] (2026-12-10 18:30Z) Checked #1942's two follow-ups. `internal/controller` `TestCutoffWorkspaceSurvivesProfileMoveAndCheckpointResume` passes on Linux (1.1 s). `internal/checkpoint` did not fit the lane's 20-minute package limit: the normal run 48606292520 at fc55f3280, which already had the fewer-Git-processes commits, timed out in `TestSeededSubmoduleFailuresAreNoticesAndConfigurationIsADeclaredLoss`, while the isolated run 48606287157 passed all 304 tests. The isolated run 48614103727 measured the package's test time on the runner at 869 s. Fix: every checkpoint test but one now calls `t.Parallel` (da6df603e; Linux 121 s to 53 s, clean under `-race`). Remaining: confirm the fit in normal run 48617865035.
- [x] (2026-12-10 18:20Z) Milestone 1, part one: `go/scripts/test-isolated.sh` runs each test with `-test.v`, lists every skipped test with the lines it logged (its reason), and prints the tests' summed time and the slowest ten (1af649d5d).
- [ ] Milestone 1, part two: isolated runs of every package at b871f91bd: 48614091805 (worker), 48614097598 (controller, daemon), 48614103727 (checkpoint, sessionruntime, cmd/mj, cmd/mj-worker), 48614109205 (store, core and the rest; still running when this was written). The skip lists are summarised under Artifacts and Notes. Remaining: the audit of every skip against the Decision Log (most of the reasons are new work items; see Surprises).
- [ ] Milestone 2: remove the two remaining local-bare skips in internal/daemon (delegated to a background agent on 2026-12-10; not yet reported).
- [x] (2026-12-10 19:00Z) Milestone 3, all four gaps, each with a test that fails before the fix: one file URL interpretation, chosen by the URL's shape on every platform (74fe1812d); the OpenCode index test's home set through `USERPROFILE` too (e8ec81c5b); 8.3 short names spelled long before the session index respells a project path (57cb481e8); `mj new --target <unknown>` refused by naming the targets there are (b90bf13fa). Remaining: their Windows proof in isolated run 48617872226.
- [ ] Milestone 4: reconcile the Rust-era Windows issues #1291, #1293, #1296, #1297, #1299, #1300 with the Go lane and close or rescope each with evidence.
- [x] (2026-12-10 19:10Z) Found on the way: `TestDaemonAPIExchange` failed on Windows because 07d02212f added `unsupported` to rejected runtimes without updating `daemon-api-exchange-windows.txt`; the golden now has it (da6df603e).

## Surprises & Discoveries

- Observation: Go's `os.Pipe` on Windows returns synchronous anonymous pipes; `SetReadDeadline` fails on them, so a reader blocked on one cannot be stopped while any process holds the write end. Go 1.25 and later add an overlapped handle passed to `os.NewFile` to the runtime poller, so an overlapped named pipe's read end does take deadlines.
  Evidence: `$(go env GOROOT)/src/os/file_windows.go` `newFile` calls `windows.IsNonblock` for `kindNewFile` and initialises the poller with it; `go/internal/core/targets_windows.go` `outputPipe` relies on this.

- Observation: on Windows Go maps `ENOTDIR` and `ERROR_PATH_NOT_FOUND` to the same error, so `errors.Is(err, fs.ErrNotExist)` is true when a regular file stands where a directory was expected. Code that treats "not exist" as "empty" silently hid a broken layout.
  Evidence: fixed in `go/internal/mjimport/import.go` (`importDirectoryAbsent`) and in the Grok adapter of `go/internal/brokksessionwiki`.

- Observation: the cron search in `go/internal/worker/util_mcp_cron_schedule.go` never returned on "slim" zone data (Go's bundled `zoneinfo.zip`, which a Windows host reads): past the listed transitions, `time.Time.ZoneBounds` on 31 December of a leap year returns an end that does not advance.
  Evidence: reproduced on Linux with `ZONEINFO=$(go env GOROOT)/lib/time/zoneinfo.zip`; fixed in 34904f8b2.

- Observation: the isolated mode of the Windows lane (`go/scripts/test-isolated.sh`) runs under Git Bash, where `HOME` is set; the normal lane step runs under PowerShell, where only `USERPROFILE` is. A test that reads `HOME` can pass isolated and fail in the normal lane.
  Evidence: `internal/checkpoint` `TestProjectMemoryReplicaAcceptsAnSSHHomeRelativePath`, "test HOME is missing", run 48592228527.

- Observation: the Windows runner's Git has `core.autocrlf=true`, its temporary directory is the 8.3 short name `C:\Users\RUNNER~1\AppData\Local\Temp`, Windows paths are limited to 260 characters unless Git is told `core.longpaths`, `python3` is on PATH, and `/bin/sh` scripts do not run (Git Bash's `sh` is on PATH only in the isolated mode).

- Observation: the isolated mode prints only failing tests, so nobody could prove from a log that a test ran rather than skipped on Windows. Several agents had to argue it from the code. Milestone 1 fixes this.

- Observation: Linux CI (`go.yml`) has been red since merge c16e8261a for an unrelated reason: `internal/daemon` `TestHTTPRuntimeChangesServesLargeFramesAndWaitsWithoutUpgradeAdmission` ("an empty delta moved the cursor"). It belongs to another contributor's mailbox-wake work and is tracked as issue #1945. Do not fix it under this plan unless its owner asks; do not mistake it for a regression from Windows work.


- Observation: the Windows skips are an order of magnitude more than this plan assumed. The isolated runs at b871f91bd list 267 skipped tests in internal/controller and 165 in internal/daemon, against the 38 local-bare skips the plan counted. Most carry reasons inherited from the Rust port that say only "Unix only", "Rust: #[cfg(unix)]" or "the Rust test is unix only" (controller 83 + 59 + 11, daemon 117 + 11 + 11 + 6 + 3), which is exactly the "works differently" class the owner's rule forbids, plus #1292 (a local managed checkout runs mkdir and needs POSIX paths, 45 tests) and #1291 (local bare, 32 controller tests).
  Evidence: `skipped tests of ./internal/controller (267)` and `skipped tests of ./internal/daemon (165)` in job 149394079813 of run 48614097598; the grouped reasons are under Artifacts and Notes.

- Observation: skips are not the only way a test avoids Windows. 1,372 of the module's 9,877 test functions sit in files with a `unix`, `linux`, `linux || darwin` or `!windows` build constraint (or a `_unix_test.go`/`_linux_test.go` name), so Windows never compiles them and no log names them. The largest groups: internal/worker 649, internal/cli 99, internal/core 91, internal/workerreview 79, internal/workerstaging 69, cmd/mj 53, cmd/mj-worker 40. Some are genuinely Unix-only (PTY, signals, the Linux-only microvm, 36); many cover features a Windows worker or controller has.
  Evidence: counted with a scan of `//go:build` lines in `go/**/_test.go` at f4a41bee1.

- Observation: on the runner, the checkpoint tests' own time adds up to 869 s when they run one after another, against 112 s on Linux; the slowest are the 1 GiB transcript move (62 s), the line-ending restore matrix (45 s) and the Review* teardown tests (16 to 39 s each). A Windows process start is the cost: every Git command is one.
  Evidence: `tests of ./internal/checkpoint take 869s one after another` in run 48614103727.

- Observation: a normal lane run hit `panic: runtime error: growslice: len out of range` inside `log/slog` (`commonHandler.newHandleState`, the `ReplaceAttr` branch of the default handler) from `sessionruntime.logCredentialTransfer` in `TestTheNewestLoginIsDeliveredAndJudgedWhenAnotherPassReplacedThePinnedOne`. The default handler has no `ReplaceAttr`, so the handler's memory was not what the code wrote; the Windows-only `unsafe` code in `go/internal/core/subprocess_windows.go` and the overlapped pipe in `targets_windows.go` were read and look correct. Not reproduced yet.
  Evidence: run 48606292520, job 149366042031.

- Observation: upstream commit 58ba3c2da left `go/internal/sessionruntime/session_manager_actor.go` unformatted (`gofmt -l` lists it); it belongs to that commit's author.

## Decision Log

- Decision: remove the lane's package exclusion list entirely once the last package passed, instead of keeping an empty list.
  Rationale: a new package is then covered without editing the workflow; a failing package shows up in the lane rather than being silently left out.
  Date/Author: 2026-12-10, parent session.

- Decision: on Windows, a target command whose caller owns its process tree starts inside a kill-on-close job object (`core.SpawnChildInJob`); cancelling terminates the job and the end of the command closes it.
  Rationale: this is the Windows counterpart of the Unix process group the same code uses; without it a cancelled command's descendants outlived it and held its pipes. The alternative, a fixture that made a stand-in exit with its launcher, hid the defect and was rejected by the owner.
  Date/Author: 2026-12-10, parent session.

- Decision: keep a Windows skip only where Windows lacks the feature today, and name the issue that adds it in the skip reason. The skips kept on that basis: worker integrations (issue #1798), owner-only file permissions (issue #1788), managed harness installation (issue #1792), Kimi session keys in checkpoints (issue #1795), the Antigravity workspace URI (issue #1942, format never observed), and shared SSH connections, which a Windows controller does not use.
  Rationale: the owner's rule; each of those features is absent on Windows, not merely different.
  Date/Author: 2026-12-10, parent session.

- Decision: do not guess how agy (the Antigravity CLI) spells a Windows directory as a workspace URI.
  Rationale: no observation exists; a guessed format would make the test pass and the product wrong. It needs a capture from a real agy on Windows.
  Date/Author: 2026-12-10, checkpoint agent and parent session.


## Outcomes & Retrospective

As of 2026-12-10 the Windows lane runs the whole module. The pass found real product defects on Windows in process-tree cancellation, the user shell, path handling of recorded session paths, project-key case, a missing file lock for `authorized_keys`, a cron hang on slim zone data, PATH lookups ignoring executable extensions, and checkpoint restore fidelity. The lesson: on Windows, a failing test was a product defect more often than a test defect, and the cheapest fix (a skip or a fixture pin) usually hid it. Remaining work is in the milestones below.


## Context and Orientation

The Go module is `go/` at the repository root. `go/AGENTS.md` does not exist; the repository rules are in `AGENTS.md` at the root, which a contributor must read first (git rules: commit to the current branch and push to `origin/master`, merge rather than rebase when a push is rejected; testing rules: which tests to add, how to run focused tests).

The Windows CI lane is `.github/workflows/go-windows.yml`, one job on a native Windows runner. It builds and vets the module, then its step "go test" runs `go test -count=1 -timeout 20m ./...` under PowerShell; the limit is per package, and the slowest package (internal/worker) took 741 seconds there. A manual dispatch with the `isolate` input instead runs `go/scripts/test-isolated.sh` for each named package under Git Bash: it builds the package's test binary once and runs every test in its own process, four at a time, printing only the output of failing tests. That mode exists because a panic or a timeout ends a package's test process and hides every later test.

To dispatch and read the lane:

    # from the repository root
    gh workflow run go-windows.yml --ref master -f commit=$(git rev-parse HEAD)
    gh workflow run go-windows.yml --ref master -f commit=$(git rev-parse HEAD) -f isolate="./internal/checkpoint ./internal/worker"
    gh run list --workflow go-windows.yml --limit 5 --json databaseId,headSha,status,conclusion
    gh run watch <run id>
    gh run view <run id> --json jobs            # gives the job id
    gh api --allow-escape-sequences repos/BrokkAi/mjolnir/actions/jobs/<job id>/logs > windows.log

Read logs through `gh api`, not `gh run view --log`, which drops long lines. Each log line starts with a 29-character timestamp; `cut -c30-` removes it. In an isolated run, `running the N tests of <package>` is followed either by `all N tests of <package> passed` or by `=== FAILED: <test>` blocks and a `failing tests of <package>:` summary.

Useful helpers that already exist, so a contributor does not reinvent them: `core.SpawnChildInJob` and `core.OwnedJob` (`go/internal/core/subprocess_windows.go`) start a process inside a kill-on-close job; `core.ShortTempDir` gives a short temporary directory for Git under the 260-character limit; `sessionruntime.StandInProgram` (`go/internal/sessionruntime/worker_client_test_fixtures.go`) writes a Python stand-in program that runs on every platform (a `.cmd` launcher on Windows); `core.EnableTestFixtures` makes store reads unpooled so Windows can delete a test's database; `core.Join` joins a path on a target (always `/`), while `path/filepath` is for paths on this machine; `core.IsAbsoluteOnHostOrTarget` accepts both spellings for recorded paths; `harnessinstall.FindExecutableOnPath` searches a PATH the way the platform does, including Windows executable extensions.

A "local bare" session is one whose worker runs directly on the controller's machine; a Windows controller runs none (`core.HostRunsWorkers` is false on Windows), so its `localhost` target does not exist there.


## Plan of Work

Milestone 1 makes skips visible. Change `go/scripts/test-isolated.sh` so that each per-test process runs with `-test.v`, and so that it prints, after the per-package result, the names of tests that reported `--- SKIP` together with their skip reasons (keep printing full output only for failures; the log must stay readable). The script also runs on macOS in its lane, so use only POSIX shell and the tools it already uses, and keep the existing glob-based handling of result files (the comment in the script explains why `find` and `sort` are avoided on Windows). Then dispatch an isolated run for every package (split across a few dispatches, as on 2026-12-10, so each finishes in about 40 minutes), collect the skip lists, and add them to this plan under Artifacts and Notes. Acceptance: the log of an isolated run names every skipped test; each one either matches a reason recorded in the Decision Log, or becomes a work item here.

Milestone 2 removes the two skips left in `go/internal/daemon/daemon_session_move_fenced_test.go` through `skipWithoutLocalBareFixture` (defined in `go/internal/daemon/daemon_tests_support_test.go`): `TestDormantFencedFailedMoveCancelSettlesCancelled` and `TestSourceStopRecoveryRestoresRunningWithoutDaemonRestart`. Both start a recovery that probes the worker and reads or clears the worker root's accepted suspend with the daemon's own process executor; on a container record that becomes `docker exec … sh -c '<probe script>'` and needs something that actually runs those scripts against a worker root. Build a stand-in `docker` program with `sessionruntime.StandInProgram` that executes the requested script with a real shell found by the test (Git for Windows ships `sh.exe`; locate it from `git --exec-path` rather than assuming PATH), with the container's absolute paths mapped onto a directory inside the test's data directory. The controller's park tests already use a similar stand-in (`parkContainer` in `go/internal/controller`, commit 435618dda); reuse its mapping. Acceptance: the two tests run and pass in an isolated Windows run of internal/daemon, and still pass on Linux.

Milestone 3 closes small product gaps found on 2026-12-10, each with a test that fails before the fix:

The two file URL parsers disagree. `core.FileURLPath` (`go/internal/core/file_url.go`) accepts `file://C:/...` and, on Windows, rejects a POSIX `file:///work/x`; `antigravityFileURI` (`go/internal/brokksessionwiki/adapters_antigravity.go`) does the opposite. Decide which URLs Mjolnir must read (recorded URLs come from harnesses running on Linux, macOS or Windows), make one function own that interpretation, and have the other call it.

Two tests in `go/internal/brokksessionwiki`, `sync_guard_test.go` and `adapters_opencode_index_test.go`, set only `HOME`. On Windows the home is `USERPROFILE`, so they may read the runner's real home. Set both, the way `TestArchiveOnPruneServesAndForgets` in the same package now does, and check that the tests still prove what they claim.

A project path recorded with an 8.3 short name (`C:\Users\RUNNER~1\...`) keys separately from its long-name spelling in the session index, because `onDiskCase` in `go/internal/brokksessionwiki/util.go` respells by listing directory entries and a short name matches none. Resolve a component that contains `~` to its long name (the Windows API `GetLongPathNameW`, available as `windows.GetLongPathName`) before respelling, only on Windows.

On Windows, `mj new --target localhost` refuses by asking for a workspace instead of saying that Windows has no `localhost` target. Find where `mj new` resolves its target (`inferNewSessionInputs` in `go/internal/cli/api_commands.go`) and make an unknown target name its own refusal that lists the targets that exist, on every platform. This follows the repository rule that a refusal must say exactly how to proceed.

Milestone 4 reconciles the Rust-era Windows issues. Issues #1291, #1293, #1296, #1297, #1299 and #1300 were written against the removed Rust controller and list Rust test names. For each, find the Go counterparts (search the Go tests for the behaviour each Rust test named), check them in the Milestone 1 skip lists and the latest green Windows lane, and either close the issue with a comment naming the Go tests and the run id, or rewrite it around what is still missing on Windows. Issue #1296 in particular: its cancellation part is done (b95e4cd11); check relay worker recovery and PID records.


## Concrete Steps

Work from the repository root unless a step says `go/`. For any Go change, run the focused tests on Linux first (`go/scripts/go-dev test ./internal/<pkg> -run '<names>' -count=1`, from `go/`; confirm the filter matched, because Go prints `[no tests to run]` and still succeeds), then `gofmt -l` on changed files, then `go vet` for the package and also `GOOS=windows go vet` and `GOOS=darwin go vet` (from `go/`). Commit only the files you changed, push to `origin/master`, then dispatch one isolated Windows run for the touched packages. Batch fixes so each Windows round covers several of them; a round takes 10 to 40 minutes depending on the packages.

Before pushing any change to a package the worker links, run `go/scripts/go-dev test ./internal/logfmt -count=1`: a new import reachable from `go/cmd/mj-worker` must be listed in `go/worker-build-inputs.txt` and given an entry in `goPackageCrates` in `go/internal/logfmt/logging.go`. Treat any output of `gofmt -l .` (from `go/`) as a failure.


## Validation and Acceptance

The plan is complete when a normal Windows lane run on master (dispatched as above, no `isolate`) passes; when an isolated run of every package, with Milestone 1's skip reporting, shows no skip whose reason is not in the Decision Log; when the two daemon tests of Milestone 2 run on Windows; when each Milestone 3 gap has a test that failed before and passes after; and when issues #1291 to #1300 are closed or rewritten with evidence. Linux CI must stay as green as it was before each change; issue #1945 is a known unrelated failure.


## Idempotence and Recovery

Every step is a code change plus a CI run, so each can be repeated. A Windows run that fails for an unrelated flake should be investigated rather than rerun blindly (the repository treats flaky tests as defects): one such case on 2026-12-10 was a timing test that measured from the wrong clock (f5b9f67bc). If a push is rejected, `git fetch origin && git merge origin/master` and push again; never rebase.


## Artifacts and Notes

Windows runs that established the current state: whole lane at d8cb3ead8 and later; isolated runs per package 48581157815 (session index and import), 48581705077 (sessionruntime), 48581257799 (store and small packages), 48582062898 and 48592463730 (controller and daemon), 48584734334 (checkpoint), 48566061638 (worker). The skip lists from Milestone 1 go here.


## Interfaces and Dependencies

No new libraries are needed. Windows system calls come from `golang.org/x/sys/windows`, already a dependency. Keep platform code in `_windows.go` and `_unix.go` files beside the shared code, as `go/internal/core/targets_windows.go` and `go/internal/worker/user_shell_windows.go` do, and keep one owner for each fact (for example one function that interprets a file URL).


Revision note (2026-12-10, parent session): first version, written at the end of the session that took every package onto the Windows lane, so that another agent can continue from this file alone.
