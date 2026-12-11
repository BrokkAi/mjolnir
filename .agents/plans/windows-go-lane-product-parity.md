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
- [x] (2026-12-10 18:30Z) Checked #1942's two follow-ups. `internal/controller` `TestCutoffWorkspaceSurvivesProfileMoveAndCheckpointResume` passes on Linux (1.1 s). `internal/checkpoint` did not fit the lane's 20-minute package limit: the normal run 48606292520 at fc55f3280, which already had the fewer-Git-processes commits, timed out in `TestSeededSubmoduleFailuresAreNoticesAndConfigurationIsADeclaredLoss`, while the isolated run 48606287157 passed all 304 tests. The isolated run 48614103727 measured the package's test time on the runner at 869 s. Fix: every checkpoint test but one now calls `t.Parallel` (da6df603e; Linux 121 s to 53 s, clean under `-race`). Confirmed: the package passes inside the limit in normal runs 48617865035 (878 s) and 48625810464 (930 s).
- [x] (2026-12-10 18:20Z) Milestone 1, part one: `go/scripts/test-isolated.sh` runs each test with `-test.v`, lists every skipped test with the lines it logged (its reason), and prints the tests' summed time and the slowest ten (1af649d5d).
- [x] (2026-12-10 19:50Z) Milestone 1, part two: isolated runs of every package at b871f91bd, 48614091805 (worker), 48614097598 (controller, daemon), 48614103727 (checkpoint, sessionruntime, cmd/mj, cmd/mj-worker), 48614109205 (store, core and the rest; its only failure is the dispatch naming `./scripts/ptysmoke`, which has no Windows files). Every package passed except internal/daemon's #1945 and the stale Windows golden. 792 tests skipped; the audit is under Artifacts and Notes and its work items are Milestones 5 and 6.
- [x] (2026-12-10 19:40Z) Milestone 2: the two daemon tests run once per placement the host has, local bare on Unix and a stand-in Docker container on every host (a7987c382, merged in 769d047e7). The stand-in is the test binary copied as `docker`; it runs `exec` commands with a real `sh` (on Windows Git's `<git --exec-path>/../../../bin/sh.exe`) and maps `/var/lib/hel` and `/workspace` into the data directory. `skipWithoutLocalBareFixture` is gone from internal/daemon. On Windows the source-stop test first failed (run 48618809155): the close-cut fixture saved a local bare record before the test moved it into the container, and its relay ran `sh` from PATH. `controller.CloseCutControllerPlaced` places the session before the first save, and the relay runs under `sessionruntime.POSIXShell` (20b29a2c9). Both tests ran and passed in isolated run 48625816025.
- [x] (2026-12-10 19:00Z) Milestone 3, all four gaps, each with a test that fails before the fix: one file URL interpretation, chosen by the URL's shape on every platform (74fe1812d); the OpenCode index test's home set through `USERPROFILE` too (e8ec81c5b); 8.3 short names spelled long before the session index respells a project path (57cb481e8); `mj new --target <unknown>` refused by naming the targets there are (b90bf13fa). All ran and passed on Windows in isolated run 48617872226 (none skipped).
- [x] (2026-12-10 21:30Z) Milestone 4, fixes: the four executor tests of #1296/#1297 run with a portable child (1accb3957) and the four #1300 skips are lifted (751b602eb), all passing in isolated run 48618809155; the eight sessionruntime recovery tests of #1296 run under `sessionruntime.POSIXShell` (7a8d6e020, then 0480c95cf, which respells only absolute paths).
- [x] (2026-12-10 21:30Z) Milestone 4, issues: #1300 closed with evidence (run 48618809155). #1291, #1292, #1293, #1297 and #1299 rewritten: each body now opens with a "Go status" section listing the Go tests that still skip on Windows, measured from the isolated runs, above the Rust-era description.
- [x] (2026-12-10 22:10Z) Milestone 4, #1296: all 316 sessionruntime tests pass on Windows (isolated run 48633527076); #1296 rewritten around what remains (the controller exact-checkout retry test, and a Windows test that a controller finds a worker by its recorded PID). #1942 got a status comment; its only open item is the Antigravity workspace URI.
- [ ] Follow-ups found in Milestone 4: the 50 `#1291`, 46 `#1292`, 31 `#1293`, 10 `#1297` and 1 `#1299` skips listed in those issues' "Go status" sections (part of Milestone 5's work).
- [x] (2026-12-11 01:50Z) Milestone 5, third batch: 3e6c1d019 lifted 27 inherited skips in cmd/mj, brokksessionwiki, buildcache, checkpoint, sessionruntime, setup, wiretypes and worker. Run 48686639110: worker (823 tests) and wiretypes pass apart from upstream regressions; the start-lock fence test wrote a path blob as UTF-8 where the store uses UTF-16 on Windows (fixed in the test, the product was consistent); three cmd/mj upgrade tests fail on every platform with `duplicate column name: pin_id`, the upstream migration regression #1972. An agent is on the 14 remaining failures (path keys, modes, Windows-forbidden file names, machine probes, profile fixtures).
- [x] (2026-12-11 01:30Z) Rust-era issues: #1293, #1296, #1297 and #1300 closed with evidence; #1291 (local bare, owner decision pending), #1292 (local managed checkout runs POSIX tools on the controller, which the checkpoint export reaches on Windows) and #1299 (store replacement under an idle reader) remain open.
- [ ] Milestone 5: remove the 474 skips whose only reason is an inherited "Unix only" (controller 161, daemon 141, core 45, targets 37, cli 29, harnessinstall 9, others), package by package.
  - [x] (2026-12-10 23:10Z) Owner: these tests must run on Windows too, even where the test runs differently there. Experiment for daemon and controller: dbe1ee433 removes every Windows skip there whose reason is inherited ("the Rust test is unix only", "Rust: #[cfg(unix)]") or a local-bare/shell fixture (#1291, #1296, #1297), 110 sites, mostly inside shared helpers (`checkpointTestsRequireUnix`, `suspendSkipUnlessUnix`, `liveSkipOnWindows`, `moveSessionRequireUnix`, ...). Kept: #1292, symbolic links, permission bits, the AWS stand-in script. Linux and macOS are unchanged.
  - [x] (2026-12-11 02:10Z) Owner decision: a Windows controller runs local sessions (Decision Log); the 228 local bare tests become that feature's proof, planned in `.agents/plans/windows-local-sessions.md`.
  - [x] (2026-12-10 21:00Z) Run 48639879967 read: daemon skips 165 -> 16, controller 267 -> 38; about 150 lifted tests pass on Windows; 257 failed. 227 of those record a local bare session, which a Windows controller does not run (the store refuses its worker root; the managed-checkout and bare-project refusals are the same class, since `ManagedWorktreeTargetLocal` exists only for local bare targets). They call `skipLocalBareOnWindows` (#1291: needs the stand-in container placement), and the 20 helpers left empty are gone (58ab91b8f). The owner was asked (decision card) whether to convert them to the container placement or give a Windows controller local sessions; recommendation: convert, family by family (about 30 fixture helpers).
  - [x] (2026-12-10 22:30Z) Of the other 30: real product defect fixed, the destination's archive check parsed `sha256sum "$file"`, which escapes a file name with a backslash and prefixes the hash with `\` (50f65d69c, also the host cache's hashing snippet); fixtures fixed: target-side scripts run under `core.POSIXShell` (bb57fc58a; 2a11fb0a3; report directory script), container paths joined with `core.Join`, a mode compared with the one the platform gave, #1788 mode guard, a portable Linux worker provided where a release ships one, the stand-in SSH host's paths translated with `core.POSIXShellPathOnHost` and its HOME asked of it (`remoteHome`). Background agents are fixing the export/restore CRLF group and the SSH-proxy/process group.
  - [x] (2026-12-10 22:00Z) `core.InstallFakeCommand` works on Windows (83c5d810a): `<program>.exe` is a launcher built once from source embedded in core that runs a copy of the dispatcher under `core.POSIXShell`, arguments passed exactly; the dispatcher's bytes follow the launcher's so a fake worker carries its stamp. `POSIXShell` moved from sessionruntime to core (one owner). 61 test files use fake commands; their Windows skips ("the fixture is a shell script") can now be lifted.
  - [x] (2026-12-10 23:00Z) Proven on Windows: run 48657656944 (core all 1,248 pass; the launcher's first user, `TestCancelledContainerSuspendProbeRecordsRollbackForRecovery`, passes), the transport agent's run 48651043797, the export agent's run 48661146409. The export agent found two more product defects: the stopped-session export diffed its scratch checkout under the host's `core.autocrlf`, losing the session's line endings and dropping files whose only change was line endings, on Linux too with `input` (25f8947f0, scratch Git runs with `autocrlf=false`; the test now covers unset/true/input everywhere); and `checkpoint.fileURLPath` turned `file://C:\repo` into the UNC path `//C:\repo` (0051a51bb). That function reads a URL as Git does (no `..` resolution, since it probes the path Git clones), which is why it is not `core.FileURLPath`, the URL-standard reading for recorded harness URLs.
  - [x] (2026-12-10 23:10Z) Shell-fixture skips lifted in core (storage probe), server (image engine EOF), controller (EC2 ingress, through the fake-command launcher) and chat (large clipboard image) (691ade34d's parent); proof pending in run 48665972104.
  - [x] (2026-12-10 23:20Z) Experiment for core, targets, cli, harnessinstall: ccc16734b's parent lifted their inherited skips; run 48666878017 cut skips (core 45 -> 14, targets 37 -> 11, cli 29 -> 3) and named 40 failures.
  - [x] core (2026-12-11 00:10Z): product fix, `core.Normalize` keeps a target path's POSIX separators on Windows (#1293's `\`-joined cache paths); 26 SSH tests skip through `skipWithoutSSHConnectionSharing` (Windows OpenSSH has no ControlMaster; accepted in the Decision Log); the fake-command launcher passes arguments through the environment because the MSYS runtime takes `'` as a quote on a Windows command line (7b3fd2017's parent); `core.POSIXShellPath` and `core.POSIXShellKeepingPATH` join the shell helpers. Run 48671921445: core 1,259 tests, 40 skipped, 2 failures, one fixed since (drive-path mount rule) and one upstream (`TestRelayWireWritesEmptyCollectionsAsSerdeDoes`, also red on Linux since Jonathan Ellis's finish-pin commits, 9366fbdbe and neighbours).
  - [x] targets and harnessinstall (agent, run 48673360545, all pass): product fixes, the shutdown coordinator decides every termination request in one function (Unix and Windows listeners only report what arrived; 92ff5f960) and `IsExecutableFile` requires a PATHEXT extension on Windows (4502231f1); 4 skips with issues (3 local bare, #1291; the host filesystem probe, which nothing runs against a Windows host).
  - [x] cli (agent, run 48677382397, all 296 pass): product fix, `mj fetch --ls` gave a symlink the size of the link itself on Windows instead of its target's length (7774c1a65); the EC2 fakes were extensionless scripts Windows' PATH search does not see, so the real `aws`/`ssh` ran; they are fake commands now, and Python fakes run with `MSYS2_ARG_CONV_EXCL='*'` so Git's shell does not rewrite their arguments (acba53b33, d88eb79ba). Left: `TestEbsSetupSelectsNonRootEbs...` still says only "Linux" (an EC2 host's EBS script under local bash; needs shell-spelled paths).
  - [x] (2026-12-11 00:40Z) #1293: run 48675588897 ran the 30 lifted tests; the clone-cache GC tests (#1297) pass; 20 play this machine as a Linux cache host, which a Windows controller's own machine is not (`CacheHost.Platform` answers Windows without probing; the requirement that the cache host is Linux stays), so they skip through `skipLocalLinuxCacheHostOnWindows`; two install fixtures moved to the POSIX shell (c8e20e508's parent). Then the SSH install stand-in needed its script in the environment (MSYS quoting), a `flock` for the stand-in Linux host, and the installed path read through `core.POSIXShellPathOnHost`. internal/buildcache passes all 72 tests on Windows (run 48684441897), internal/setup all 87 (run 48677980313); #1293 closed with that evidence.
  - [x] (2026-12-11 00:50Z) #1297 closed: every test it listed passes on Windows; its one product gap, the checkpoint export's scratch restore running `mkdir`/`rm`/`test` on the controller through the local managed-clone restore, moved to #1292, which owns those commands.
  - [ ] Found, not yet fixed: the stopped-session export restores into a scratch directory with `mkdir`, `mv` and `rm` run on the controller, which a Windows controller without Git's tools on PATH lacks (#1297's class); `TestACloseCheckpointCancelsARunningTurnWithoutRestartingTheWorker` left `relay.db` open at cleanup once (the process/SSH agent is on it).
- [ ] Milestone 6: bring the 1,372 test functions behind Unix build constraints onto Windows where the feature exists there (worker 649 first).
  - [x] (2026-12-11 05:30Z) internal/worker (agent): all 1,393 test functions compile on Windows (823 before); run 48714691575: 1,291 run and pass, 102 skip, each through `skipOnWindows` with a named issue (`go/internal/worker/test_windows_gaps_test.go`: in-place reload #1794, review gate #1796, client terminals #1797, MCP tools #1798, harness resolution #1792, build-tool caches #1995, others); files that stay Unix-only say why (discovery, project tools #1964, Git sandbox #1796, utility MCP #1798, suspend publication #1795). Product defects fixed (1d266f0cb): no Windows session could start its harness, because the worker wrote its gh/git/ssh launchers through `/bin/sh`; publishing a recovered checkout over an existing directory failed with "Access is denied" instead of reporting it; core's Windows `openDirNoFollow` did not report ENOTDIR. Filed: #1994 (credential-free mode may be bypassed on Windows because the gh/git wrappers are POSIX scripts; security boundary), #1995 (build-tool caches).
  - [x] (2026-12-11 08:40Z) Normal lane state: run 48741925282 at cec5b122b fails 3 tests, down from 12 in 48720982371 (the EC2 fixtures now spell host paths physically through `core.POSIXShellPath`, cec5b122b; the worker's `HOME` failure in the PowerShell lane was fixed upstream). All three pass on Linux and in isolated Windows runs, so they depend on the normal lane: `TestStoredSummaryBurstsLeaveTheBlockingPoolAvailable` (cli; a daemon of the same test binary answered protocol 133 to a 132 client), `TestCrashRecoverySelectsLaunchSegments` (daemon; a daemon log segment is still open at cleanup, twice), `TestRoleScopedMintsForOneProfileRunTogether` (sessionruntime). Next after the local sessions agent: one agent stabilises these, then Milestone 6 resumes package by package (one agent at a time, the owner's preference).
  - [ ] Next: cli 99, core 91, workerreview 79, workerstaging 69, cmd/mj 53, cmd/mj-worker 40, accounts 37, buildcache 35, sessionruntime 31, daemon 30, workermcp 27, controller 26 (microvm 36 is Linux-only by design).
  - Survey (2026-12-10, not committed): retagging internal/worker's 59 `//go:build unix` test files as `unix || windows` (and the `!unix` counterparts as `!unix && !windows`, moving `worker_runtime_root_owner_windows_test.go` aside) leaves about 60 compile errors (`GOOS=windows go test -gcflags=-e -c ./internal/worker`): Unix calls in test helpers (`syscall.Kill` 9, `Mkfifo` 4, `Socketpair` 3, `Flock`, `Umask`, `Stat_t`, `Dup`, `unix.FcntlInt`) and product functions that exist only on Unix (`discoveryProbe`, `publishAndWake`, `preserveDiscovery`, `WorkerRootOwnerFromReexec`, ...; the project-tools discovery is #1798).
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

- Observation: a fixture that spells "every argument" with `/` for Windows also rewrites a script's escapes: `printf '%s\n'` became `printf '%s/n'`. The first diagnosis (e34f2ec88) blamed MSYS for altering an environment value and was wrong; 0480c95cf respells only absolute paths and reverts it.
  Evidence: isolated run 48626302532, "worker liveness probe returned unexpected output \"dead/n\"".

- Observation: more upstream regressions surfaced while running whole packages on Windows, all failing on Linux too and none from this plan: `TestRelayWireWritesEmptyCollectionsAsSerdeDoes` (core) and `TestRichSnapshotRoundTripAndSinglePartUpdate` (worker) since the finish-pin work (98c2e5999, 9366fbdbe), and the store upgrade from an old revision failing with `duplicate column name: pin_id` (#1972), which breaks the cmd/mj upgrade tests.
  Evidence: runs 48671921445 and 48686639110; local Linux runs.

- Observation: two regressions from other work show up in the Windows lane and fail on Linux too: three internal/store state-equality tests since 98c22eaa6 (SnapshotMap B+tree; bisected; issue #1947), and `TestGoldenSessionInstructionsByDurableRole` (internal/worker) since 40214caff changed the delegation instructions without the golden. Neither is a Windows defect.
  Evidence: normal runs 48617865035 and 48625810464; local Linux runs at b805226ba.

- Observation: in the normal lane, where up to four packages share the runner, a few timing tests failed once and passed in isolation: `TestADaemonThatDiesDuringTheHandoffWaitIsReplaced` (cmd/mj), `TestAcpSupervisorDrainsLargeReplyAfterBridgeExits` (cmd/mj-worker; its bridge is a PowerShell loop over 262,144 bytes with a 20 s limit), `TestBootstrapPollKeepsTailsAvailableAndCancelsTheOldFamilyScope` (daemon). `TestAutoAfkActivityOverTransportInvalidatesQueuedExpiryWithoutPublication` (daemon) failed in both normal runs, with the revision one ahead of the one it captured; it passes in isolated runs. Not investigated yet.
  Evidence: normal runs 48617865035 and 48625810464.

- Observation: a run must not be dispatched at a merge that combines a rename with another agent's new callers of the old name. 83c5d810a moved `POSIXShell` to core while bb57fc58a, merged in the same push, called `sessionruntime.POSIXShell`, so master's controller and daemon tests did not build until 8d1f3eb4a, and run 48651494916 was cancelled. When several agents push to master, grep for the old name after every merge.
  Evidence: `undefined: sessionruntime.POSIXShell` at controller_worktree_tests_b_test.go:817.

- Observation: Git for Windows' shell is an MSYS program, and the MSYS runtime parses its Windows command line itself: it takes `'` as a quote and treats backslashes its own way, so a word holding `'` (Go wraps an argument in double quotes only when it holds a space) or a script holding POSIX quoting such as `'\''` reaches the shell altered. Text a fixture hands that shell, arguments or scripts, must travel in the environment (`MJ_FAKE_ARG_<i>` in the fake-command launcher; `eval "$MJ_REMOTE_SCRIPT"` in the build cache's SSH install stand-in). Other fixtures that pass a script to `core.POSIXShell` with `-c` work while their text holds no such quoting; move them the same way when one does.
  Evidence: runs 48666878017 (`quote'and$dollar` arrived as `quoteand$dollar`) and 48677980313 (`unexpected EOF while looking for matching` quote).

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


- Decision: run the `internal/checkpoint` tests in parallel.
  Rationale: the tests share nothing but the `git` binary (each builds repositories in its own temporary directory; one test changes directory and TMPDIR and stays sequential). Linux went from 121 s to 53 s and stays clean under `-race`. It was first done to fit the 20-minute package limit, which the next decision retires as a goal.
  Date/Author: 2026-12-10, second session.

- Decision: the Windows and macOS lanes run `go test -timeout 45m`, not 20m, and fitting a package under the per-package timeout is not a goal of this plan.
  Rationale: the owner: making packages fit an arbitrary limit is the wrong thing to optimise. 20m was set on 2026-12-09 (de6e1b18f), when the slowest Windows package took under 5 minutes; healthy packages now take up to 16 there. The flag exists only so a hung test prints its stack before the job's own 90-minute limit kills the runner without one; 45m keeps that (a package starts at most about 34 minutes into the job) and stays far from any healthy package.
  Date/Author: 2026-12-10, owner and second session.

- Decision: a `file://` URL is read by its shape on every host: a first segment that is a drive (`C:`, `C|`, `c%3A`) gives a Windows path, anything else a POSIX path; a host gives a UNC path on Windows only. `core.FileURLPath` owns this and the session index's Antigravity reader calls it.
  Rationale: a recorded URL can come from a harness on any platform, so the reading machine's platform must not decide how to spell it. A host names another machine, which only Windows opens, so that part stays platform-dependent.
  Date/Author: 2026-12-10, second session.

- Decision: a test whose subject is a local bare session on Unix runs once per placement the host has (local bare on Unix, a stand-in container everywhere), as the controller's park tests already did (435618dda); the daemon's stand-in container is the test binary copied as `docker`, not `sessionruntime.StandInProgram`.
  Rationale: the local bare branch and the container branch are different product code, so both stay covered. On Windows a `.cmd` launcher ends its command line at the first line feed, and every probe script is multi-line.
  Date/Author: 2026-12-10, Milestone 2 agent and second session.

- Decision: finish Milestones 1 to 4 as written and plan the inherited skips and the build-constraint exclusions as Milestones 5 and 6, rather than expand this session's scope.
  Rationale: the measured work is an order of magnitude larger than the first version of this plan; the owner was asked (decision card) and was away, and this was the recommended, reversible option.
  Date/Author: 2026-12-10, second session.

- Decision: a Windows controller will run local sessions (native Windows sessions on the controller's own machine), instead of moving the 228 local bare tests onto a stand-in container.
  Rationale: the owner (2026-12-11, decision card): there are few Windows containers in practice, so a native Windows session can only run locally or on a Windows SSH host, and users should have the local one. The local bare tests then run on Windows against the real product. The feature gets its own ExecPlan (`.agents/plans/windows-local-sessions.md`); the `skipLocalBareOnWindows` skips (#1291) stay until it lands and are removed by it.
  Date/Author: 2026-12-11, owner and second session.

## Outcomes & Retrospective

(2026-12-11 09:00Z, handoff to a Windows agent.) State for whoever continues:

Done. Milestones 1 to 4 of this plan. Milestone 5 for every package except the local bare tests, which wait on native Windows sessions (`skipLocalBareOnWindows`, #1291). Milestone 6 for internal/worker (1,393 tests compile on Windows; 1,291 run). Rust-era issues #1293, #1296, #1297, #1300 closed with evidence. About 25 Windows product defects fixed on the way, each named in Progress or Surprises with its commit.

Open, in the order to take them:
1. Native Windows sessions: `.agents/plans/windows-local-sessions.md`. Milestones 1 and 2 are done; Milestones 3 and 4 (local launch, relay, probe, stop, cleanup, then turning `LocalSessionsAvailable` on for Windows) are the next work; see that plan's Progress for what the last agent pushed. When it lands, remove the `skipLocalBareOnWindows` calls (its Milestone 5) and close #1291.
2. The normal Windows lane's last three failures (run 48741925282), all passing on Linux and in isolated runs: `TestStoredSummaryBurstsLeaveTheBlockingPoolAvailable` (cli), `TestCrashRecoverySelectsLaunchSegments` (daemon; a log segment still open at cleanup), `TestRoleScopedMintsForOneProfileRunTogether` (sessionruntime).
3. Milestone 6 for the other packages with Unix-only test files: cli 99, core 91, workerreview 79, workerstaging 69, cmd/mj 53, cmd/mj-worker 40, accounts 37, buildcache 35, sessionruntime 31, daemon 30, workermcp 27, controller 26, and smaller ones (microvm stays Linux-only). Method: retag, give helpers Windows forms (see `go/internal/worker/test_windows_gaps_test.go`), run isolated on Windows, fix product or fixture, skip only for a missing feature with its issue.
4. Issues found and left for their owners: #1994 (credential-free mode may be bypassed on Windows; security), #1995 (build-tool caches), #1982 (sandbox and host mbx folders), #1292 (local managed checkouts run POSIX tools; the checkpoint export reaches them on Windows), #1299 (store replacement under an idle reader), #1788 (owner-only ACLs, now also the GitHub App key check). Upstream regressions not from this work: #1972 (store upgrade fails with duplicate column `pin_id`; urgent), #1947, #1945, and the finish-pin test failures.

Lessons: on Windows a failing test was a product defect more often than not, and a skip or fixture pin usually hid one. Git for Windows' shell is MSYS, which rewrites its own command line and spells paths its own way: hand it text through the environment and paths through `core.POSIXShellPath` / `core.POSIXShellPathOnHost`. Fake commands run on Windows through `core.InstallFakeCommand`'s launcher. Normal-lane and isolated-lane results differ (PowerShell has no `HOME`; Git Bash does), so check both. Running several agents against one Windows runner queue made runs slow; one at a time is enough.

(2026-12-10, second session.) Milestones 1 to 4 are done. The isolated lane mode now names every skipped test with its reason and reports test time, and the audit found 792 Windows skips. Both daemon local-bare skips are gone. The four small product gaps are fixed, each with a test: file URLs read by their shape, OpenCode's home isolated through `USERPROFILE`, 8.3 short names keyed long, and `mj new` refusing an unknown target. Of the Rust-era issues, #1300 is closed and #1291, #1292, #1293, #1296, #1297 and #1299 now name the Go tests that still skip. The package timeout of both native lanes is now 45 minutes, a hang detector rather than a speed budget (Decision Log). The lesson of the first session held: the lifted skips mostly exposed fixtures that only Unix could run (`sh -c`, an extensionless `podman`, a local bare record saved before a test could move it), and the product already worked. The exception was a fixture bug of this session's own (a blanket path respelling that rewrote a script's escapes). What remains is Milestones 5 and 6, an order of magnitude more than this plan first assumed: 474 inherited "Unix only" skips and 1,372 tests compiled only for Unix. The normal lane also needs the three upstream regressions fixed (#1945, #1947, the session-instructions golden from 40214caff) and the timing failures listed under Surprises investigated before it can be green.

As of 2026-12-10 the Windows lane runs the whole module. The pass found real product defects on Windows in process-tree cancellation, the user shell, path handling of recorded session paths, project-key case, a missing file lock for `authorized_keys`, a cron hang on slim zone data, PATH lookups ignoring executable extensions, and checkpoint restore fidelity. The lesson: on Windows, a failing test was a product defect more often than a test defect, and the cheapest fix (a skip or a fixture pin) usually hid it. Remaining work is in the milestones below.


## Context and Orientation

The Go module is `go/` at the repository root. `go/AGENTS.md` does not exist; the repository rules are in `AGENTS.md` at the root, which a contributor must read first (git rules: commit to the current branch and push to `origin/master`, merge rather than rebase when a push is rejected; testing rules: which tests to add, how to run focused tests).

The Windows CI lane is `.github/workflows/go-windows.yml`, one job on a native Windows runner. It builds and vets the module, then its step "go test" runs `go test -count=1 -timeout 45m ./...` under PowerShell; the step takes about 30 minutes, and the slowest packages (internal/worker, internal/checkpoint) take 11 to 16 minutes there. The timeout only makes a hung test print its stack before the job's 90-minute limit; it is not a speed budget. A manual dispatch with the `isolate` input instead runs `go/scripts/test-isolated.sh` for each named package under Git Bash: it builds the package's test binary once and runs every test in its own process, four at a time, printing only the output of failing tests. That mode exists because a panic or a timeout ends a package's test process and hides every later test.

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


Milestone 5 removes the skips whose only reason is inherited from the Rust port ("Unix only", "Rust: #[cfg(unix)]", "the Rust test is unix only"): 474 tests, listed by package under Artifacts and Notes. Work package by package, controller and daemon first. For each test, read what it exercises: a local bare session gets a second placement on a stand-in container (Milestone 2's `daemon_stand_in_container_test.go`, the controller's `parkContainer`); a POSIX script that runs on a target runs under the stand-in's real shell (`sh.exe` from Git for Windows); a script that runs on the controller is a product defect on Windows (#1297's class) and gets a Go implementation; symbolic links and permission bits use their Windows forms (privileged or developer-mode symlinks, ACLs). A skip stays only with an issue for a feature Windows lacks. Acceptance: an isolated run of the package lists no skip outside the Decision Log's accepted reasons.

Milestone 6 does the same for the 1,372 test functions in files with a `unix`, `linux` or `!windows` build constraint, which Windows never compiles and no log names. Find them with a scan of `//go:build` lines and `_unix_test.go`/`_linux_test.go` names. internal/worker holds 649 of them; the Windows worker exists (native Windows sessions), so most of its tests should build there. Move a test out of a constrained file when its subject exists on Windows, keeping genuinely platform-only tests (PTY, signals, the Linux-only microvm) where they are. Acceptance: each remaining constrained test file says in a comment which platform feature it needs.

## Concrete Steps

Work from the repository root unless a step says `go/`. For any Go change, run the focused tests on Linux first (`go/scripts/go-dev test ./internal/<pkg> -run '<names>' -count=1`, from `go/`; confirm the filter matched, because Go prints `[no tests to run]` and still succeeds), then `gofmt -l` on changed files, then `go vet` for the package and also `GOOS=windows go vet` and `GOOS=darwin go vet` (from `go/`). Commit only the files you changed, push to `origin/master`, then dispatch one isolated Windows run for the touched packages. Batch fixes so each Windows round covers several of them; a round takes 10 to 40 minutes depending on the packages.

Before pushing any change to a package the worker links, run `go/scripts/go-dev test ./internal/logfmt -count=1`: a new import reachable from `go/cmd/mj-worker` must be listed in `go/worker-build-inputs.txt` and given an entry in `goPackageCrates` in `go/internal/logfmt/logging.go`. Treat any output of `gofmt -l .` (from `go/`) as a failure.


## Validation and Acceptance

The plan is complete when a normal Windows lane run on master (dispatched as above, no `isolate`) passes; when an isolated run of every package, with Milestone 1's skip reporting, shows no skip whose reason is not in the Decision Log; when the two daemon tests of Milestone 2 run on Windows; when each Milestone 3 gap has a test that failed before and passes after; and when issues #1291 to #1300 are closed or rewritten with evidence. Linux CI must stay as green as it was before each change; issue #1945 is a known unrelated failure.


## Idempotence and Recovery

Every step is a code change plus a CI run, so each can be repeated. A Windows run that fails for an unrelated flake should be investigated rather than rerun blindly (the repository treats flaky tests as defects): one such case on 2026-12-10 was a timing test that measured from the wrong clock (f5b9f67bc). If a push is rejected, `git fetch origin && git merge origin/master` and push again; never rebase.


## Artifacts and Notes

Windows runs that established the current state: whole lane at d8cb3ead8 and later; isolated runs per package 48581157815 (session index and import), 48581705077 (sessionruntime), 48581257799 (store and small packages), 48582062898 and 48592463730 (controller and daemon), 48584734334 (checkpoint), 48566061638 (worker). Milestone 1's audit, from the isolated runs at b871f91bd (reasons grouped by a script over the logs; counts are tests):

    474 inherited "Unix only" / "Rust: #[cfg(unix)]" / "Linux only", no missing feature named
        (controller 161, daemon 141, core 45, targets 37, cli 29, harnessinstall 9) -> Milestone 5
     52 #1291 local bare (controller 42, daemon 4, workerstaging 3, mjimport 2, sessionruntime 1)
     46 #1292 a local managed checkout runs mkdir and needs POSIX paths (controller 46)
     43 #1792 managed harness installation (harnessinstall; 40 of them say only "Unix only")
     46 opt-in tests that need credentials, Docker, a benchmark flag or network on every platform
     31 #1293 mbx cache host paths (buildcache 28, setup 2, controller 1)
     17 symbolic links ("need privileges"); 6 POSIX permission bits; 4 non-UTF-8 file names
     15 macOS-only features (Apple container, Keychain) - accepted
     14 the fixture is a POSIX shell script (daemon 6, core 3, controller 2, ...) -> the stand-in shell of Milestone 2
     12 #1296, 11 #1297, 4 #1300, 1 #1299, 3 #1798, 2 #1795, 1 no shared SSH
      1 NTFS cannot hold two names differing only in case - accepted

Accepted on the Decision Log's basis: #1792, #1788, #1798, #1795, no shared SSH, macOS-only features, NTFS case-insensitivity, and the opt-in tests (they skip on Linux too). Everything else is a work item. Symbolic links and permission bits are features Windows has in another form (developer-mode or privileged symlinks; ACLs), so they belong to Milestone 5, not to the accepted list.

Milestone 4's mapping of the Rust-era issues to Go tests (Windows status at b871f91bd): #1291's 28 Rust tests: 18 have Go counterparts that still skip (controller network Git, lifecycle, provisioning, recovery scan, resume, worker staging), 3 in workerstaging and mjimport skip, 7 (move preparation, reviewer staging) have no Go test of that name. #1293's 31: the 21 ported buildcache and setup tests all skip under #1293; 10 have no Go test of that name. #1296's 12: the 3 executor tests now run (this plan); 8 sessionruntime recovery tests and the controller exact-checkout retry still skip; the worker daemon PID test was not ported. #1297's 12: the bounded executor test now runs; the git cache GC tests (buildcache), the report directory script (controller) and the dead-worker probe (workerstaging) still skip; the 4 worker daemon tests were not ported. #1299: the Kimi lock tests pass on Windows (df75c9f65); the idle-reader store replacement still skips. #1300: 4 skips lifted (this plan), the review settings tests were not ported.

The skip lists from Milestone 1 go here.


## Interfaces and Dependencies

No new libraries are needed. Windows system calls come from `golang.org/x/sys/windows`, already a dependency. Keep platform code in `_windows.go` and `_unix.go` files beside the shared code, as `go/internal/core/targets_windows.go` and `go/internal/worker/user_shell_windows.go` do, and keep one owner for each fact (for example one function that interprets a file URL).


Revision note (2026-12-10 23:40Z, after the move): Milestone 5 experiment read and acted on; fake commands on Windows; product fix for the archive hash check; decision card on the local-bare tests.

Revision note (2026-12-10 23:10Z, second session): Milestone 5 started with the daemon/controller experiment; Milestone 6 compile survey recorded; written as a pause point before moving the session.

Revision note (2026-12-10 22:40Z, second session): the per-package timeout of the Windows and macOS lanes is 45m, and fitting under it is no longer a goal (owner).

Revision note (2026-12-10 22:10Z, second session): Milestone 4 finished (#1296 proven on Windows and rewritten, #1942 status recorded), an Outcomes entry added, and the remaining follow-ups listed in Progress.

Revision note (2026-12-10 20:00Z, second session): recorded #1942's follow-ups (checkpoint did not fit the package limit; fixed by running its tests in parallel), Milestone 1's skip reporting and the audit of all 792 Windows skips, Milestone 2 and 3 as done, the Rust-era issue mapping for Milestone 4, and two new milestones (5: inherited "Unix only" skips; 6: tests behind Unix build constraints), because the measured skips are an order of magnitude more than the first version assumed. The owner was asked how to scope Milestones 5 and 6; this session proceeded on the recommended option, finishing 1 to 4 and planning 5 and 6.

Revision note (2026-12-10, parent session): first version, written at the end of the session that took every package onto the Windows lane, so that another agent can continue from this file alone.

Revision note (2026-12-11 09:00Z, second session): handoff state written into Outcomes & Retrospective.
