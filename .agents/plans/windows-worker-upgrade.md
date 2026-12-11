# Upgrade an idle Windows worker in the background, as POSIX workers are

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It implements GitHub issue #1793.


## Purpose / Big Picture

Mjolnir's daemon replaces a session's worker with the daemon's own build when the worker is idle, so that after the user installs a new release every session moves to the new worker without being destroyed or restarted by hand. Sessions on a Windows computer reached over SSH (an SSH target with `os = "windows"`) are skipped: their worker stays on whatever build started it, forever.

After this plan, an idle Windows worker is replaced in the background exactly like a POSIX one: the daemon uploads the new worker, prepares the managed harness, swaps the worker in while no turn is running, and reconnects; a busy worker or one with a live terminal shell is left alone until it becomes idle. To see it working: start a Windows session with an older build, let it go idle, start the daemon of a newer build, and watch the session's worker process ID and build identity change while the conversation and checkout stay intact.


## Progress

- [x] (2026-12-10 22:30Z) Reconnaissance (report: `.mj/agents/dc1610af6c8272441fd72818fd25d790/recon.md`, not checked in) and the parent's probe of running-executable replacement on `minastirith`; plan written.
- [x] (2026-12-10 23:40Z) Plan revised after review by the MJ Advisor session (findings in `.mj/agents/1e8ff0be769e597877cdebe4179a8156/findings.md` of that session's clone).
- [x] (2026-12-10) Milestone 1: Go store, promotion, verified repair and collection pushed as ca7edfc2d; native tests and Windows CI lane 48670271420 passed.
- [x] (2026-12-11) Milestone 2 landed on master as 678e21e7b, including the host-store runner, Windows control contract and ownership probe. The worker-store filesystem boundary was extracted after the Windows CI import-closure failure; native store tests and the import guard passed.
- [x] (2026-12-11) Follow-up #2012 landed as ead5c3ab1: local Windows recovery and destroy use the prepared-store lifecycle and birth-qualified ownership controls.
- [x] (2026-12-11) Milestone 3: managed-harness Milestone 4 landed as 56bbea098 and the daemon skip is removed. The `minastirith` live proof covered deferral, replacement and interruption recovery; the separate Windows workspace-check fix landed. The EC2 two-daemon race passed after store-unlink fix 865a54574: two baseline workers upgraded during 122 paced collection passes, both concurrent creates succeeded, and all four worker roots linked the same store image.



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


- Observation: after the upstream merge, the old-worker compatibility fixture seeded relay state with the new test binary. Its newly added `finished_key_pins` field is unknown to the old worker, which correctly refused state from a newer build. The fixture lets the old executable create its own relay before the new probe reads it; no downgrade compatibility is required.


## Decision Log

- Decision: the reviewed round-3 recovery design supersedes the old no-upload acceptance. The installed worker control proves death without staging; recovery then publishes the pinned build if the restart needs it, and later sessions reuse it.
  Date/Author: 2026-12-11, parent after Milestone 3 acceptance review.

- Decision: accept unchanged worker PID throughout the busy turn and open shell as the deferral proof. Drop the requested log-reason lines: the shared observer omits non-quiet sessions on every platform, and Windows inherits that shared behavior.
  Date/Author: 2026-12-11, parent after Milestone 3 live proof.

- Decision: Windows store links, prepared pins and stale links use POSIX-semantics unlink through a share-delete handle. Windows Server 2022 refused legacy deletion of any hardlink to a running image, but POSIX unlink succeeded, including from the same running path. Deletion opens reparse points themselves so a stale symlink cannot remove its target. Unsupported filesystems fail visibly with their name and the affected path.
  Date/Author: 2026-12-11, parent after Milestone 3 two-daemon race.

- Decision: Windows recovery does not use the POSIX managed-worktree existence check. The worker checks its working directory at startup and records a typed, visible missing-directory failure; POSIX recovery retains its existing precheck.
  Date/Author: 2026-12-11, parent after Milestone 3 live proof.

- Decision: local Windows destroy drains the birth-qualified recorded job in-process before removing files on every successful kill-stop path, including a free worker lock; cancellation and stop errors still prevent deletion.
  Date/Author: 2026-12-11, parent after #2012 round 10 review.


- Proposed (awaiting user decision): remove the per-digest download gate so a stalled download does not hold another caller; cancellation of each caller's HTTP transfer and cache-lock wait remains tracked by #2011.
  Date/Author: 2026-12-11, parent recommendation after #2012 round 9 review.


- Decision: local Windows recovery scans executable digests with cancellation; local destroy returns cancellation, timeout and unrelated control failures before deleting files. The pre-existing non-cancellable recursive removal of local worker and profile trees is deferred to #2036.
  Date/Author: 2026-12-11, parent after #2012 round 8 review.


- Decision: warm URL pins must pass both the build-stamp and SHA-256 checks in one read before their verification is memoized; corrupted cached artifacts are captured as startup-pin failures.
  Date/Author: 2026-12-11, parent after #2012 round 7 review.


- Decision: one launch-config replacement writes local Windows roots atomically in-process for install, restart and recovery. Capture verifies warm URL pins alongside local pins before publishing the startup snapshot; cold downloads are verified on publication and successful checks are memoized by digest. The startup capture does not download remote artifacts.
  A cold pin's first stamp check remains part of its existing download; downloads under a worker permit are tracked by #1991 and download cancellation by #2011. Warm cached artifacts are checked before the snapshot is published, outside lifecycle locks.
  Date/Author: 2026-12-11, repository owner and parent after #2012 round 6 check-in.


- Decision: skip the local Windows preflight liveness probe; the admitted observation alone decides whether preparation is needed. Move the Windows launcher recovery integration assertion to sessionruntime so worker tests do not import daemon staging or runtime packages.
  Date/Author: 2026-12-11, parent after #2012 round 5 review.

- Decision: local Windows preflight liveness never triggers worker preparation. Only the admitted observation can request preparation; SSH retains its existing preflight behavior.
  Date/Author: 2026-12-11, parent after #2012 round 4 review.

- Decision: #2012 recovery uses the unlocked full-storage check only as a preparation hint; the admitted observation owns the result, and a preparation it requests runs once outside the permit without repeating that hint. Preparation uses the path and digest of the same verified startup pin, with the Windows local-host requirement for local roots. Local Windows launch configuration and installed-image digests are handled in-process; stale launch configuration is atomically rewritten and retains `windows_worker_store`. The workerstore move carries the cancellable local store implementation; `sessiontypes/lib.go` carries the in-memory local refresh plan.
  Date/Author: 2026-12-11, repository owner after #2012 round 3 check-in.

- Decision: local Windows create and upgrade share one cancellable store path. Its cross-process lock wait polls with backoff and its copy and store hashing check the preparation executor's cancellation; SSH store commands keep their existing blocking lock. Local control errors preserve stderr and wrapped executor cancellation.
  Date/Author: 2026-12-11, parent after #2012 round 2 review.

- Decision: a preparation skipped on an unlocked full-storage hint does not consume recovery's single preparation retry; a subsequent admitted storage check permits the real preparation without repeating the stale hint. Unknown ownership on a still-full host stays unknown.
  Date/Author: 2026-12-11, parent after #2012 review.

- Decision: local Windows recovery follows the same prepared-pin lifecycle and missing-executable rule as SSH. The local daemon observes the existing root lock in process, and destroy stops the identified owner using the existing birth-qualified worker job before removing files. Readiness and diagnosis use one coherent lock/record observation. The stager interface owns both local checks and stop; #2012 must land before local sessions are offered.
  Date/Author: 2026-12-11, parent after the local-sessions plan merge.
- Decision: move the Windows store filesystem implementation and its white-box tests into `internal/workerstore`, shared by worker dispatch and daemon staging without importing daemon-side `workerstaging` into the worker. The worker identity input list and the log package mapping include the new package; staging integration tests stay in place. This fixes the native CI import-closure regression.
  Date/Author: 2026-12-11, parent after Windows CI comparison.


- Decision: the Windows store uses the shared `core.OpenWindowsFile` for link metadata, digest reads and timestamp updates, with read/write/delete sharing and long-path handling.
  Date/Author: 2026-12-11, parent after Milestone 2.

- Decision: preserve upstream local Windows behavior in the master merge; #2012 tracks applying this store lifecycle and missing-executable ownership rule before local Windows sessions are enabled.
  Date/Author: 2026-12-11, parent after upstream merge review.

- Decision: Windows store checks use the runner start marker; transport errors and started failures are reported, while an unlaunched helper or digest mismatch permits one upload. An existing helper refused by Windows may cause one unhelpful upload, whose publication reports the actual error and whose upload is later collected.
  Date/Author: 2026-12-11, parent after round 22 review.

- Decision: the daemon's startup pin is the sole build identity for locked recovery and failed-wake evidence. Remote pin digests and content-addressed local pin paths identify the host helper without a download; a missing pin is a configuration error, and missing host helpers remain unknown until preparation. Manual changes to builds after startup are unsupported.
  Date/Author: 2026-12-11, repository owner after round 21 review.

- Decision: failed Windows wake settlement probes liveness first and, only for a dead worker, reads exit evidence through the already published build without publishing or waiting for the store lock under the worker permit.
  Date/Author: 2026-12-11, parent after round 20 review.

- Decision: deleting a unique Windows prepared pin or a completed unique upload directory does not take the store lock; concurrent collection sees either the still-pinned entry or one ready for collection, while link creation remains serialized. Cache-hit linking collects in its existing locked section, with no separate collection command. Missing entries during sweep or collection are harmless.
  Date/Author: 2026-12-11, parent after store cleanup audit.

- Decision: preparation is the sole owner of the installed-build comparison, returning not prepared, current, or a prepared pin; admitted recovery uses that result without a second digest read. Prepared-pin cleanup uses the shutdown-only executor so cancellation of preparation cannot strand the link.
  Date/Author: 2026-12-11, parent after round 19 review.

- Proposed (awaiting repository owner decision): recovery prepares and pins the candidate beneath an existing root outside its swap admission and worker permit, under cancellable worker-preparation admission. The admitted decision uses only read-only evidence and lock-free promotion, with its own executor; pin cleanup belongs to preparation after the swap releases ownership. Full storage skips preparation but is reported only by an admitted restart decision. This supersedes the no-wait store-link and pre-admission storage decisions below.
  Date/Author: 2026-12-10, parent recommendation after round 18 review.

- Decision: permit-held Windows store links use a nonblocking store lock and request preparation on contention. Collection is housekeeping: admitted links omit it, and collection failures after publication or linking are logged without failing the work.
  Date/Author: 2026-12-10, parent after round 17 review.

- Decision: permit-held Windows staging tries per-session and per-digest gates without waiting; contention requests preparation outside admission. Full storage blocks publication but establishes no liveness, so an unknown first probe proceeds to the admitted observation and is never labeled a dead worker on that evidence alone.
  Date/Author: 2026-12-10, parent after round 16 review.

- Decision: admitted recovery alone may request one preparation when its exit read or frozen-liveness fallback needs the host-store helper. Preparation releases admission and the worker permit, checks storage, and retries the complete observation; a helper that ran and reported an access, I/O or ownership error remains unknown. Other read-only consumers and stop/start recovery do not acquire this retry.
  Date/Author: 2026-12-10, repository owner after round 15 review.

- Decision: each failed-exit-read path follows its existing POSIX behavior on both platforms: relay recovery reports the error and retries, while failed unpark logs it and rolls a dead worker back to parked. Windows prepares its unpark evidence build after the wake intent is durable and outside daemon admission. Prepared recovery staging is closed on every outcome and its registration is released when Windows promotion consumes the pin.
  Date/Author: 2026-12-10, parent after round 13 review.

- Decision: recovery checks measured storage before publishing and stages only from a published Windows entry while holding its permit. A missing entry releases admission and permit, prepares once, then retries; a second miss fails for the next scheduled recovery. Other existing cross-platform permit-held staging paths are tracked by #1991.
  Date/Author: 2026-12-10, parent after round 14 review.

- Decision: accept that a missing Windows root executable may leave ownership unknown for the lifetime of the daemon when its pinned build cannot be read; restarting the daemon recaptures its sources, and destroying the session is also available. The repeated source resolution is tracked by #1988, and the runner's retry after a lost SSH reply by #1987. Runner invocations use an explicit dispatch mode that emits start and exit markers for every operation; ordinary controls remain unchanged.
  Date/Author: 2026-12-10, repository owner after round 12 review.

- Decision: Windows recovery asks the installed worker for liveness before preparing any store evidence. Alive or starting workers reconnect without uploading; dead or unknown triggers pre-admission preparation for the exit-only read or the missing-control fallback. A failed recovery exit-record read is unknown and cannot authorize recovery; failed unpark follows the later decision above. A successfully read but malformed record is logged and treated as unusable evidence, as before this change.
  Date/Author: 2026-12-10, parent after rounds 10 and 11 review.

- Decision: the pre-lock relaunch window exists on Unix too (`StartWorkerCommand`, `worker_binary_process.go:582-607`; liveness via `WorkerRootOwnerIsHeld`) and is tracked by #1981. Windows matches Unix recovery: frozen liveness, exit-only read and existing relaunch branches, with no Windows-only pending-intent guard.
  Date/Author: 2026-12-10, parent after cross-platform review.

- Decision: Windows readiness and read-only suspension diagnosis use one host-store process to inspect ownership and records coherently under the root lock. Held is occupied even without an identified PID; absent ownership, lock or record errors are unknown. Stale records do not prove the present launch. Recovery retains the frozen liveness and independent exit-only read. Frozen controls execute directly; a read-only Go fallback distinguishes a missing executable from denied access without installing a newer build.
  Windows readiness records are diagnostic only, and suspension reopening is withheld until launch-bound evidence exists; follow-up #1981 tracks the launch ID. The person sees why and can destroy the session; Windows Resume remains gated.
  Date/Author: 2026-12-10, repository owner via review check-in.

- Decision: refine the Go-probe decision after round 8: the installed session executable's frozen `holder` and `liveness` controls own every Windows liveness decision. A missing executable means no worker ran from it; nonzero, invalid or unloadable controls are unknown. These commands never stage a new build or compose a record-reading script. The Go host-store probe supplies startup and exit evidence only; its absence cannot change a liveness decision. Recovery retains pre-admission ensure for evidence, and read-only diagnostics never install.
  Rationale: the repository requires stopping and checking an older worker without staging a newer daemon build.
  Date/Author: 2026-12-10, parent after round 8 review.

- Decision: Windows recovery prepares the daemon build before taking recovery admission or a worker permit. Once admission or a permit is held, record reads use a read-only store handle; after the round 8 refinement, liveness decisions use the installed worker control and need no store build. An evicted or unavailable evidence build is reported without an upload while holding admission. Direct tools without admission may still use the runner's ensure and safe retry. The platform probe is master’s direct `cmd.exe` environment probe, not PowerShell.
  Date/Author: 2026-12-10, parent after round 7 review.

- Decision: a native host-store worker subcommand reads Windows worker records and root ownership, with explicit held, free and unknown outcomes. The shared host-store runner uses start/exit markers to distinguish a safe retry; admission-held readiness and read-only diagnosis never install. Exit-only reads remain independent. Recovery and readiness never treat unknown ownership as death or proof of a never-started worker. This supersedes the cmd-based probe and missing-executable liveness decisions below.
  The parent authorized narrow supporting changes to the suspension reopen check in `controller_lifecycle.go` and the failed-unpark exit-only read in `controller_subagent_park.go`; `sessiontypes/lib.go`, `controller_provisioning.go` and `sessionruntime/readiness.go` carry the same ownership result through unowned consumers.
  Date/Author: 2026-12-10, user after the round 6 check-in.


- Decision: read Windows startup and exit records with cmd's `type` even when the root worker is missing or cannot load; a missing or empty record becomes JSON null. Holder is attempted only when the executable exists. Run `%SystemRoot%\System32\tar.exe` directly so a different tar on PATH cannot change archive behavior; the Windows installation directory is not hard-coded.
  Date/Author: 2026-12-10, parent after review.

- Decision: the direct Windows control path checks the fixed worker executable with cmd's built-in `if exist`. A missing root answers dead for liveness and success with no output for holder or stop; an existing root runs the requested control command. This keeps failed-create cleanup from requiring a staged binary.
  Date/Author: 2026-12-10, parent after review.

- Decision: candidate self-verification addresses transport corruption, not an attacker who can already write the user's Windows home. The worker executes before its self-check; same-account tampering is outside this boundary. Tar extraction errors, self-digest verification and atomic store publication detect corruption.
  Date/Author: 2026-12-10, user after the no-PowerShell decision; review override recorded by parent.

- Decision: `EnsureWindowsWorkerPublished` publishes or verifies the daemon's worker on a Windows host without a session or pin, refreshing the entry's timestamp under the store lock. Its consumer's subcommands write `hel-run-start` before any work and `hel-run-exit: <n>` at completion; the runner retries once only if no start line exists, never if a start has no trailer, and removes both markers without changing stdout.
  Date/Author: 2026-12-10, parent after advisor review.

- Decision: the suspend/resume track replaces `WindowsCleanupCommand` with its pinned-store runner after this track's pin API lands, including the failed-create case. The shared `PowershellHomePath` remains temporarily for other tracks' callers; the no-PowerShell track removes it after the last caller is gone. This sequence unblocks the pinned cleanup while the user’s no-PowerShell decision remains the final requirement.
  Date/Author: 2026-12-10, parent after coordinating ownership.

- Decision: Mjolnir runs no PowerShell on Windows targets; direct worker subcommands own verification, publication, cleanup, digest and record reads, and tar.exe transfers executables and profile trees. The candidate hashes its running image before touching the store and exits 77 on mismatch. A cache verify failure triggers a fresh upload and store repair. Go publication and staging sweeps use the store lock. This supersedes every PowerShell decision below. The separate suspend/resume track owns pinned root cleanup, including a failed create with no root executable.
  Date/Author: 2026-12-10, user after review check-in.

- Decision: supersede tar-based private configuration staging with a native worker subcommand that takes raw stdin, verifies its expected length, flushes a private temporary file and atomically renames it over the destination. Windows first launch links the executable before writing launch.json, ownership.json and peer.json; the existing profile-tree tar transfer remains. Upgrade, recovery and profile refresh use the same writer. A pre-release Windows worker lacking the subcommand reports that the session must be destroyed and recreated. The Windows retained-worker probe in `workerlaunch/worker_launch.go`, first-launch ordering in `workerstaging/worker_binary_install.go`, and recovery error context in `sessionruntime/session_manager_recovery.go` support this design; the other tracks do not own those sections.
  Rationale: system tar.exe cannot change into long paths, and PowerShell 5.1 coerces a null File.Replace backup path. Native stdin carries raw data; a 131072-byte SSH transfer matched SHA-256 59f410ae5e17962412e2aed4f815918f634932f2abf084f00bb638c4db017850.
  Date/Author: 2026-12-10, parent after review.

- Decision: expose `InstallWindowsWorkerAt` for a verified daemon worker pinned at an arbitrary target destination, and `targets.WindowsWorkerSubcommand` to run it. A `remove-pin` worker store operation unlinks that pin under the store lock. The suspend/resume track uses these to run raw-launch cleanup while the pin holds the image.
  Date/Author: 2026-12-10, user via parent session.

- Decision (superseded): the earlier one-Go-store design retained script-based verification and sweeping. The user's no-PowerShell decision above replaces those forms with direct worker commands. No store format version is added; an older daemon racing a newer collector is unsupported.
  Date/Author: 2026-12-10, user after round 3 design check-in.

- Decision: Windows uses the existing restart state machine in `go/internal/controller/controller_worker_restart.go` unchanged in shape: atomic idle admission, durable restart intent, promotion while the old worker runs, stop, configuration refresh, launch, reconnect. Only the target-side file operations get Windows forms.
  Rationale: `AGENTS.md` requires one owner per fact and one mechanism per job; a second Windows-only orchestration would duplicate the crash-recovery reasoning that the restart intent already carries.
  Date/Author: 2026-12-10, parent session.
- Decision: staging creates a private hard link to the new content-addressed store file (`.local\share\hel\worker-binaries\<sha256>\hel.exe`) beside the root executable under the store lock. Promotion renames it over `<worker-root>\hel.exe` with `os.Rename`. When the root already links the new entry, promotion succeeds without changing anything (POSIX does the same, `worker_binary_upgrade.go:247-253`). The root executable must always be a hard link to a store file: replace the copy fallback in `worker_binary_windows_host.go` (around 84-146) with a visible failure whose message says the session was started by an earlier development build and must be destroyed and recreated.
  Rationale: the probe shows the rename is atomic and works while the old worker runs only because the store keeps a second link to the running image; a copied root is the image's only name and cannot be replaced. Commit 0b18694f6, which added the fallback, gives no reason for it, and no Windows worker has been released, so only test sessions can have copied roots (`AGENTS.md`: no narrow fallbacks).
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: after promotion, the old worker is stopped by running the newly promoted `<worker-root>\hel.exe worker stop ...`, as on POSIX, where the installed control executable after promotion is the new one.
  Rationale: Windows `worker stop` terminates the worker's named Job Object, whose name it derives from the startup record's process ID and birth time (`go/internal/worker/worker_stop_windows.go:45-98`); any build can do that while the record format and naming stay the same. Milestone 2 adds the Windows compatibility test `AGENTS.md` requires (stop, liveness and holder of an older worker).
  Date/Author: 2026-12-10, parent session.
- Decision (superseded): the original platform-specific target command assignment is replaced by the no-PowerShell design above.
  Date/Author: 2026-12-10, parent after advisor review; superseded by user.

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

Windows workers now use the shared automatic-upgrade state machine, with preparation before idle admission and a hard-linked store image. The live `minastirith` proof observed the same worker PID during a busy turn and an open shell, one replacement afterward, preserved conversation and checkout, and recovery after interruption at promotion and after the old worker stopped. A separate recovery fix made a missing Windows working directory visible without a POSIX check.

On a disposable Windows Server 2022 host, two isolated daemons shared one store. Two baseline sessions upgraded while 122 paced real collection passes ran; two concurrent new sessions succeeded, all four roots linked store SHA-256 `acc650776ba67e7fbe552522a076183827f355911461646b80316c6f13bc7969`, and both upgraded sessions answered a prompt. Store-unlink fix 865a54574 resolved the observed inability to delete links to a mapped Windows image. Earlier unpaced and loaded runs failed Git metadata timeouts and were not counted as a pass; the pre-existing timeout is tracked by #2048. The final race used a test-only worker build identity to force a second replacement. Evidence is in the upgrade worker's `m3-live-progress.md` and `m3-store-race.md` reports.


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

Milestone 1 provides the Windows Go store: one LockFileEx lock covers digest-verified publication, replacement of corrupt entries, linking and collection. Promotion renames a private prepared hard link over the root without holding that lock. Collection visits only 64-character lowercase hex digest directories and aged `.upload-*` directories; it uses the upload directory's age, not its contents' file times. Native tests cover repair while retaining a damaged linked image under a retired store name, publication retries, mismatch refusal, concurrent publication and collection, long paths, running image replacement, and fresh versus crashed uploads.

Milestone 2 removes PowerShell from the Windows upgrade path. A candidate verifies its own digest before publishing, and a failed store verification triggers a fresh upload. Native worker subcommands own store mutation, stale staging cleanup, private configuration writes, recovery digest and record reads. Direct tar.exe transfers the executable and harness profile. Staging pins the prepared worker before idle admission; a session gate and the target store lock protect the stale-name sweep. The control contract has a checked-in Windows golden and an older-executable live check. Installed worker controls report ownership; a native host-store probe provides independent record evidence. Recovery ensures the evidence build before admission, and direct runner callers may retry only when the start marker is absent. Exit-only reads are independent and read-only diagnoses never install. Unknown ownership never authorizes a restart. The suspend/resume track owns pinned cleanup of session roots, including a failed create without a worker executable.


Milestone 3 removes the daemon skip only after managed-harness Milestone 4 lands, and runs the live acceptance scenarios and the two-daemon store race on the separate Windows host.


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

Milestone 3 is accepted with these live runs. Start the old build's daemon in `win-upgrade`, create a Windows session in a scratch Git repository on `minastirith`, send one prompt, and note the worker's process ID and build (`mj --instance win-upgrade show <session>` or the daemon log). Start a long-running turn and open the session's terminal shell. Stop the old daemon and start the new build's daemon. Observe that the old worker PID remains unchanged through the busy turn and while the terminal is open. End the turn and close the shell. Observe exactly one replacement: the managed harness prepared before the old worker stopped, a new process ID, the new build identity, the conversation intact (send "Reply with the word UPGRADED-OK" and see it), the checkout unchanged, and no leftover old worker process (`tasklist /fi "imagename eq hel.exe"` lists only the new PID for that session). Repeat with the daemon stopped right after promotion and right after the old worker's stop, and confirm the next daemon settles the restart and the session works. Also reproduce a persisted pending replacement: confirm the installed worker control proves death without uploading, then recovery publishes the pinned build when needed for restart. Confirm that a second new session uses the uploaded build without uploading again. On the second Windows host, run two isolated daemon instances against the same Windows account, upgrade and create sessions in both at the same time while collection runs (with entries aged by setting file times), and confirm no worker root is left as the only link of its image and no session fails to upgrade.


## Idempotence and Recovery

Every promotion step is a rename or link that can be retried; the restart intent records which phase finished. If a live test leaves a session broken, destroy it with `mj --instance win-upgrade destroy <id>`. Never delete files in the shared store by hand. Stop the isolated daemons at the end, and tell the parent when you no longer need the second Windows host so it can be destroyed.


## Artifacts and Notes

Native `minastirith`: promotion, collection, running-upload, pin removal, long-path, command-form, old-worker control, host-store runner, Go ownership probe and atomic private-file writer tests passed on 2026-12-10. The coherent probe tests cover a retained old worker, a paused pre-lock launch with previous records, denied executable and lock access, and a two-launch race that retains exactly one owner and its records. A 131072-byte binary SSH stdin transfer matched its local SHA-256. The old worker was built at 61c700a0c. Native lane https://github.com/BrokkAi/mjolnir/actions/runs/48670271420 passed for Milestone 1. The 2026-12-11 `win-upgrade` live proof kept PID 7000 during a busy turn and through an open terminal, then replaced it once with PID 6228; the existing conversation answered UPGRADED-OK and its checkout was unchanged. A second session linked the same store entry. Crash-after-promotion recovery answered PROMOTION-RECOVERED; crash-after-stop recovery was reproduced with the workspace fix and answered FIXED-RECOVERY-OK. A genuinely missing checkout visibly reported its missing working directory. In a repeated post-stop case, the installed worker control returned dead directly, then the pending restart settled and the session answered PENDING-RECOVERED. Detailed evidence is in the upgrade worker report directory, `m3-live-progress.md` and `workspace-recovery-live.md`.


## Interfaces and Dependencies

One Go store owns Windows publication, linking and collection under its store-wide lock. The uploaded candidate verifies its own running image before it touches the store; the Go publisher also verifies the upload and existing store entry before linking. Promotion is a lock-free rename of the staged link. A generic Windows worker-subcommand builder, sessionless `EnsureWindowsWorkerPublished`, and `NewWindowsStoreRunner`, `RunWindowsStore`, and `RunWindowsStoreReadOnly` serve the managed-harness, no-PowerShell, and suspend/resume tracks. `WindowsStoreRunner.Run` preserves program output and status when the start and exit markers are present, rejects an incomplete execution, and re-ensures once only if the start marker is absent. The read-only variant never ensures. The daemon skip remains until that track's Milestone 4 reaches master. No store format version is introduced: an older daemon's PowerShell publisher racing a newer collector is unsupported under the repository's no-downgrade policy.


Revision note (2026-12-10, first version): written by the parent session from the Track D reconnaissance and the parent's probe of running-executable replacement.

Revision note (2026-12-10, second version): folded in the MJ Advisor review. Stated the order with the managed-harness track; assigned a program to each target-side step (PowerShell for the sweep, failed-upload cleanup and digest; `tar.exe` staging for configuration files; the new executable for store mutations); added one target-side store lock and the collection rule; moved the promotion function into Milestone 1 with a helper-process mode and a CI-lane run; added the Windows compatibility test for stopping an older worker; listed the prompt-discard repair and recovery scripts; defined promotion when the root already links the entry and the copy-fallback message; named `go/internal/workerbin` for subcommands; corrected the allowlist wording and noted `MapScript`; removed the fake-harness option; moved the store-race test to a separate Windows host; added the darwin vet and lint checks, the re-review rule for conflict merges, and the interface-text rule.
