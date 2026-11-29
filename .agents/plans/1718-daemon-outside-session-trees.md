# Keep the daemon out of session process trees (#1718)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md`.

Governing issue: BrokkAi/mjolnir#1718.


## Purpose / Big Picture

On 2026-11-28 an agent session ran `mj transcript` while a newer `mj` was installed. That started the ordinary upgrade handoff from inside the session. The new main daemon was launched by that session's client. When the launcher's intermediate processes exited, Linux re-parented the daemon to the session's worker. The worker is a "child subreaper": a process that Linux makes the new parent of any orphaned descendant (`prctl(PR_SET_CHILD_SUBREAPER)`). From then on, the main daemon and every worker and connection it started were descendants of one session's worker. Stopping that worker, by parking, closing, suspending, destroying or replacing the session, would have killed the main daemon and about 240 unrelated processes, because worker stop kills the worker's whole descendant tree and its process groups.

After this work, a daemon launched by an `mj` client running inside a session is never adopted by that session's worker on a Linux host with a lingering systemd user manager, which is the user's main host. On a host where that can't be guaranteed, the daemon detects at startup that a worker is among its ancestors, logs a warning and reports it in `mj daemon status` and `mj doctor`. To see it working: in an isolated instance, start sessions A and B, run `mj daemon restart` from A's shell, then close A. The new daemon and B keep running, and B still answers a prompt.

macOS has no subreaper (orphans go to launchd), and worker stop reports "unsupported" on platforms other than Linux and macOS, so adoption is a Linux problem. The code must still build and behave unchanged on the other platforms.

This plan deliberately does NOT change which processes a worker's teardown selects. Doing that safely needs positive evidence of ownership for every process, and the user shelved that broader process-owner work (#1510) on 2026-11-11. See the Decision Log, and the follow-up issue this plan files.


## Context and Orientation

The facts below were mapped at origin/master 3f2d180fd. Re-check the line numbers before editing.

How a daemon is started. Every client start goes through `connect_or_start` and `connect_or_start_prepared` in `mj-cli/src/daemon.rs` (about lines 335-446). An absent daemon leads to `PreparedDaemon::Launch` (about 1366-1377). An upgrade, where the installed client is newer than the running daemon, goes through `ExistingDaemon::Replace` (about 1392-1406). The client sends the parameterless, frozen `DaemonAction::PrepareUpgrade`, waits for release, and launches the successor ITSELF (about 2116-2161). `mj daemon restart` stops the old daemon and launches from the caller (about 1654-1695 and 2505-2556). The host launch is `launch_daemon`, then `host_daemon_command`, then `spawn_detached` (about 774-845).

What the launch carries. `configure_host_daemon_environment` sets `MJ_CONFIG_DIR`, `MJ_DATA_DIR`, `MJ_INSTANCE` and the restored login environment, plus the working directory, on the `Command`. `spawn_detached` redirects output to the daemon log and returns the PID that `launch_daemon` then follows. `host_daemon_login_environment` already decides "is this client inside a session" from `MJ_SESSION_ID` or `MJ_SESSION_BASH_ENV`, to decide whether to restore the login environment.

On Unix, `spawn_detached` (`mj-core/src/subprocess.rs`, about 1034-1080) starts an intermediate process, which forks. The grandchild calls `setsid` and execs. The intermediate exits. The detached process is `mj daemon-wait-exit` (`mj-cli/src/daemon.rs` about 849-884, and `mj-cli/src/daemon/wait_exit.rs`). It starts `mj daemon-run` as its child and records abnormal exits. `setsid` does not change which process is the parent. When the intermediate exits, Linux gives the orphaned waiter to the nearest living ancestor that is a child subreaper, or to init if there is none. The comment at `subprocess.rs:1041`, which says the orphan goes to init, is wrong when a subreaper ancestor exists; fix it.

The existing scope path. `daemon_scope_launcher` (`mj-cli/src/daemon.rs` about 886-935) runs `daemon-run` under `systemd-run --user --scope --quiet --collect` when all of these hold:
- the user manager socket exists;
- the current cgroup is outside `user@UID.service`;
- `systemd-run` is installed;
- the account has linger enabled, because logind stops the user manager at logout without lingering.
The waiter stays outside that scope so it can record a scope-level kill. A scope gives cgroup placement (rootless Podman needs the delegated subtree) but does NOT change process parentage. An in-session client on the user's host already sits inside `user@UID.service` (for example `.../user@1000.service/app.slice/run-….scope`), so today `daemon_scope_launcher` returns None there, and the waiter starts `daemon-run` directly.

How systemd treats a transient service. With the default `KillMode=control-group`, when a service's main process exits, systemd kills everything left in the service's cgroup. A reviewer confirmed this on the user's host (systemd 259) with two short transient units: a background child died when the main process exited, and survived with `KillMode=process`. Inside a session on that host, `XDG_RUNTIME_DIR` and the bus address are unset, so they must be set (as the scope path does) to reach the user manager.

Worker teardown, for context only; this plan doesn't change it. Worker stop (`mj-worker/src/worker_stop.rs`) snapshots the leader, its process group and every descendant, then sends TERM and then SIGKILL, including group signals. Cooperative suspension SIGKILLs processes with the session's exact `MJ_SESSION_ID`, or worker descendants (`worker_stop/suspension.rs`). The worker control commands are a frozen cross-build contract (`worker_stop.rs` about 16-39). Other code in the worker and core also kills by process group (`subprocess.rs`, `supervisor.rs`, `terminal.rs`, `user_shell.rs`, `claude_mcp/monitor.rs`). None of those group signals can reach the daemon, because the waiter calls `setsid` first and so leads its own process group.


## Plan of Work

All parenting decisions live in one place: a new function in `mj-cli/src/daemon.rs`, called by both `launch_daemon` paths (fresh start, and the upgrade or restart successor). It decides how the waiter is parented. "Is this client in a session" is decided by ONE predicate, shared with `host_daemon_login_environment`, so the two can't disagree. That predicate is true when the client's environment carries `MJ_SESSION_ID` or `MJ_SESSION_BASH_ENV`, or, on Linux, when an ancestor process (found by walking `/proc/<pid>/stat` parents up to PID 1) is an mj worker. A worker is recognized by its command line `… worker run --root …`, in the argument form used by the oldest worker binary still supported. Find that form in the frozen contract notes or in old release binaries, and pin it with a test.

Milestone 1, in-session launches go through a transient user service. When the predicate is true, the host is Linux, and the SAME conditions as `daemon_scope_launcher` hold (user manager socket reachable with `XDG_RUNTIME_DIR` set, `systemd-run` installed, linger enabled), launch the WAITER with:

    systemd-run --user --collect --quiet --unit=mj-daemon-<random> \
      --description="Mjolnir daemon waiter (<instance>)" \
      -p KillMode=process -p Type=exec \
      --setenv=<NAME> …   (names only, one per variable configure_host_daemon_environment sets) \
      --working-directory=<the Command's directory> \
      -p StandardOutput=append:<daemon log> -p StandardError=append:<daemon log> \
      -- /proc/<client pid>/exe <the existing waiter arguments>

The rules for this path:
- The service holds only the waiter. On this path, the waiter ALWAYS puts `daemon-run` into its own transient scope, whatever cgroup the client was in, and skips the "outside user@UID.service" test, because the waiter is now outside every session. That keeps workers alive across daemon restarts, since they live in the daemon's scope, not the service. `KillMode=process` makes sure that the waiter exiting never takes anything with it.
- Never put variable values on the command line, because other local users can read a process's arguments in /proc. Keep the values where they are today, in the environment of the `Command` that runs `systemd-run`, and pass NAMES only with `--setenv=NAME`, which takes the value from `systemd-run`'s own environment. Confirm that form works on the oldest systemd supported. Where it is rejected, the fallback rule below applies. The unit starts from the user manager's environment plus these variables, so it is not the exact `env_clear` set today's path gives. Say so in a comment, and make sure nothing the daemon depends on comes from the user manager's environment by accident.
- The unit name holds only safe characters plus a random part, unique per launch, so a retried launch can't collide with a unit left over from a crash. An instance name can contain characters a unit name can't, so the instance goes in `--description`, as the scope path already does.
- Take the PID that `launch_daemon` follows from the unit (`systemctl --user show -p MainPID <unit>`), not from `systemd-run`. A MainPID of 0 means the waiter already exited: report it as "the launched process exited" and show the log, as today's path does. Confirm readiness through the existing startup protocol.
- The fallback is bounded. Fall back to today's path ONLY when `systemd-run` exited non-zero AND no unit exists. Once the unit exists, never start a second launch on the old path, because that would be two launches for one instance. If the waiter dies before readiness, stop the unit and report the failure, as today's path reports a waiter that died. The one exception is a unit whose result says it could not exec the waiter: that may fall back, and it is the only case after the unit starts that does.
Acceptance:
- a unit test of the parenting decision for each input: the env markers, a worker ancestor, each scope condition;
- a test that the arguments carry every variable from `configure_host_daemon_environment`, the working directory and the log path;
- the end-to-end regression in Milestone 3.

Milestone 2, the daemon reports its own ancestry, and never carries the session marker.
- `host_daemon_command` strips `MJ_SESSION_ID`, `MJ_SESSION_BASH_ENV` and any other per-session variable the worker sets, on every platform, outside any Linux-only branch. Test it.
- At startup on Linux, the daemon walks its own ancestors with the shared helper. If an mj worker is among them, it logs a WARN naming that worker's root. `mj daemon status` and `mj doctor` walk the daemon PID's ancestors locally with the same helper, with no protocol change (see the Decision Log). When a worker is an ancestor, they print "the daemon is a descendant of session <id>'s worker; stopping that session can stop the daemon. Restart the daemon from a terminal outside any session." This catches every case Milestone 1 can't prevent: hosts without a lingering user manager, an older `mj` client still running inside a session (for example a long-lived process started before the upgrade), and bootstrap when no daemon was running. It is a visible report, not a block.

Milestone 3, end-to-end regression, in the existing isolated harness (`tests/e2e/delegation.py`, or the session-shell helpers in `tests/e2e/origin_delta_suspend.py`):
1. In an isolated `--instance`, start a session A and a session B.
2. From A's shell, run `mj --instance <name> daemon restart`. Run it twice: once as a plain shell command, and once as a background task.
3. Assert that the new daemon runs in the SAME instance (its data directory), and that its PID is not a descendant of A's worker.
4. Restart the daemon once more from outside any session, and assert that B's worker survives that restart.
5. Close session A.
6. Assert that the daemon PID and B's worker are alive, and that B answers a prompt.
On a host without a lingering user manager, assert the WARN and the status line instead. Mark the regression `# Hard-won: #1718: …`.

Milestone 4, follow-up issues. File them, without fixing them here:
- (a) Worker teardown selects by descendant tree and process group, so it can reach processes it doesn't own, wherever adoption still happens. Point to the shelved #1510 process-owner work, and to a cgroup per session as the durable ownership authority: membership survives setsid, double forks and cleared environments, and `cgroup.kill` is atomic. That issue is for the user to decide.
- (b) The daemon's scope on the user's host has `OOMPolicy=stop` and thousands of tasks, so one kernel OOM kill inside the scope stops the whole scope.

Validation follows AGENTS.md. Run the touched tests and `cargo clippy -p brokk-mjolnir -p brokk-mj-core --all-targets -- -D warnings` (the Cargo package names for `mj-cli` and `mj-core`), and run the e2e scenario in an isolated instance started with `env -i`. Run `cargo test` outside the sandbox. Dispatch `nightly.yml` after pushing.


## Idempotence and Recovery

The change only affects how an in-session launch on Linux is parented, plus a startup report. Reverting it restores today's behavior. The unique unit names and `--collect` keep repeated launches clean.


## Progress

- [x] Plan reviewed by c43 (2026-11-28). GO for the revised plan, with C1 and C2 applied.
- [x] Milestone 1: in-session launches through a transient user service, with environment names, directory, log, Type=exec, the client-inode executable and MainPID (including 0) handled, plus tests (d51ceb706).
- [x] Milestone 2: per-session variables stripped on every platform; startup ancestry WARN in the daemon log, and local ancestry walks in `mj daemon status` and `mj doctor` (d51ceb706).
- [x] Milestone 3: `tests/e2e/daemon_ancestry.py` passed in an isolated instance on systemd 259 with linger: both restart forms, the same data directory, parentage, an outside restart preserving B, closing A, B replying, a competing waiter exiting on the instance lock, and cleanup of only the recorded test units.
- [ ] Milestone 4: file the teardown-ownership and OOMPolicy issues.
- [x] Fix the `subprocess.rs:1041` comment about orphans going to init (fc7b4aaef).


## Surprises & Discoveries

- Observation: not independently verified are the oldest systemd's support for `--setenv=NAME` (systemd 259 supports it), the real no-linger branch, and an injected lost StartTransientUnit acknowledgement. The lock-owner fallback and the competing-waiter path were tested separately. Evidence: the implementer's progress notes.

- Observation: `systemd-run --scope` doesn't change process parentage, so the existing scope path doesn't prevent adoption. Evidence: the incident's waiter (pid 1537468) had the session worker as its parent.
- Observation: a transient service kills its cgroup when its main process exits, under the default KillMode. Evidence: the c43 control on systemd 259 (two units; the background child died under control-group and survived under process).
- Observation: `PrepareUpgrade` is frozen and parameterless, so the outgoing daemon can't spawn its successor without a protocol change, and older daemons could never do it. Evidence: `mj-client/src/daemon.rs` about 930-960.


## Decision Log

- Decision: prevent adoption with a transient user service that holds only the waiter (KillMode=process), with `daemon-run` always in its own scope, rather than having the outgoing daemon spawn its successor.
  Rationale: it covers fresh start, restart and upgrade from older daemons with no protocol change, and it keeps workers in the daemon's scope so they survive daemon restarts.
  Date/Author: 2026-11-28, P2 lead, after c43's review (F1-F3).
- Decision: pass environment variable NAMES to `systemd-run`, never values.
  Rationale: values in arguments are readable by other local users.
  Date/Author: 2026-11-28, P2 lead, after c43's second review (C1).
- Decision (replaces C2's "no unit exists" test): any non-zero `systemd-run` may fall back to today's path. "At most one daemon per instance" is owned by the daemon's exclusive instance lock, not inferred from unit state. The client then connects to whichever daemon becomes ready, and a launched daemon that exits with StoreAlreadyOwnedError (exit 75) means "connect to the owner", not a launch failure.
  Rationale: `--collect` unloads finished and failed units, and a lost StartTransientUnit acknowledgement can report failure after acceptance, so unit state can't prove that no unit ran. The lock is verified: `mj-daemon/src/daemon/process.rs:138-143` acquires ControllerStoreGuard before the runtime starts, listeners bind later (lines 260 and 585), `mj-controller/src/controller.rs:208-240` try_locks the instance's `controller.lock` exclusively and holds it in the guard, a competing daemon returns StoreAlreadyOwnedError and exits 75 (`mj-cli/src/main.rs:675-682`), and the waiter treats that as normal (`mj-cli/src/daemon/wait_exit.rs:91`).
  Date/Author: 2026-11-28, P2 lead, after the implementer found the `--collect` ambiguity.
- Decision: in the systemd path, the waiter executable is `/proc/<client pid>/exe`, with `-p Type=exec` and a blocking `systemd-run`.
  Rationale: the waiter normally runs `/proc/self/exe` (`mj-cli/src/daemon.rs:1978-1984`, used at `:854`) to keep the current inode across upgrades. Inside a unit, that would resolve to systemd's exec helper. With Type=exec, systemd finishes the start job only after the execve succeeds, so the client is still alive, and its `/proc/<pid>/exe` still valid, when the exec resolves the path. Systemd older than 240 rejects Type=exec and takes the fallback.
  Date/Author: 2026-11-28, P2 lead, after the implementer found the `/proc/self/exe` conflict.
- Decision: the ancestry report needs no wire change. The daemon logs the WARN from its own ancestry walk at startup. `mj daemon status` and `mj doctor` walk the daemon PID's ancestors locally with the same shared helper and print the line. `DaemonStatus` is not changed.
  Rationale: `DaemonStatus` is `#[serde(deny_unknown_fields)]` (`mj-client/src/daemon.rs:1162-1171`) and old clients use `DaemonAction::Status`, so a new field would break status, stop and restart between versions. The process tree is the one owner of the fact, and reading it locally works with any daemon version.
  Date/Author: 2026-11-28, P2 lead, after the implementer found the frozen status shape.
- Decision: one "in a session" predicate, shared with `host_daemon_login_environment`.
  Rationale: two predicates for one fact can disagree.
  Date/Author: 2026-11-28, P2 lead, after c43's review (F7).
- Decision: do NOT change worker teardown selection in this plan. Report the remaining exposure visibly instead, and file the ownership question.
  Rationale: c43 showed that pruning by tree fails after adoption flattens ancestry, that dropping group signals loses reach on macOS, and that an inherited daemon marker can hide owned processes. Doing it safely needs positive ownership evidence, which is the process-owner work the user shelved in #1510. That is the user's call, not this plan's.
  Date/Author: 2026-11-28, P2 lead, after c43's review (F4-F6, F8).


## Outcomes & Retrospective

To be written at completion.
