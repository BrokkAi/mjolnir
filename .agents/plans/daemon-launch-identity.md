# Key every daemon launch by its own identity so stop, duplicates and late launches cannot interfere

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

`mj daemon stop` must not return while anything belonging to the stopped daemon is still running. Today it returns as soon as the daemon has released its store. The daemon's parent process, the exit waiter (`mj daemon-wait-exit`, which reaps the daemon and records abnormal exits), can still be running at that point. The browser reliability lab (`tests/e2e/run-browser-reliability.sh`, the scheduled "Reliability" workflow) checks for leftover processes after stop and fails on that waiter.

Two kinds of interference also exist between launches. When systemd may have accepted a launch but its reply was lost, the client starts a second, detached launcher, so one launch can have two waiters. And a waiter delayed past its launch can start a daemon later, even after a stop.

After this plan:

- Stop waits for exactly the waiter of the daemon it stopped.
- A launch's fallback waiter takes over if its service waiter dies; expired launches are fenced at the store lock.
- A late launcher cannot start a daemon after its launch has ended.
- Launches never block each other.

To see it working, run the reliability lab and the `daemon_stop` and `daemon_startup` tests named below. All of them pass, including the regressions that five rounds of review found in the earlier designs.


## Progress

- [x] (2026-12-05 00:30Z) Plan written after five review rounds on the earlier designs; the user chose this design (option 3, "per-launch identity").
- [x] (2026-12-04 23:45Z) Milestone 1: classify the outcome of starting the systemd waiter service as Accepted, Rejected or Unknown; systemd fixtures and prompt-failure regression pass.
- [x] (2026-12-04 23:47Z) Milestone 2: per-launch waiter locks, PID-matched launch sidecar and scoped stop wait; stop, startup and unchanged exit-75 regressions pass.
- [x] (2026-12-04 23:56Z) Milestone 3: launch-attributed exit records and reporting; previous-daemon, shared record and late-record integration regressions pass.
- [x] (2026-12-05) Validation: stop (3), startup (6), exit-75 (1), previous-daemon (7), exit-record (3), ambiguous and rejected fallback (1 each), and web unit tests (7) passed; clippy passed for all three crates. Browser reliability seeds 700001 and 700002 passed with zero leaks and 30 deterministic layout tests each.
- [x] (2026-12-05) Round-six fixes: fallback takeover, corrupt-sidecar stop and PID-reuse matching; stop (4), startup (7), exit-75 (1), previous-daemon (7), daemon-exit (3), clippy and browser seed 700001 passed.
- [ ] Parent review and landing.


## Surprises & Discoveries

- Observation: `DaemonMetadata` (`mj-client/src/daemon.rs:133`) is `#[serde(deny_unknown_fields)]`. Newer per-start facts (`instance_id`, `placement`) are `#[serde(skip)]` on disk so that older clients can still read `daemon.json`. A launch ID therefore cannot be added to `daemon.json`.
- Observation: `DaemonExitRecord` (`mj-core/src/daemon_exit.rs:24`) does not deny unknown fields, so an optional field there is compatible with older readers.


## Decision Log

- Decision: a same-launch fallback waits for the service waiter rather than exiting on contention. Corrupt sidecars do not prevent stopping, and PID-only records match only a legacy daemon with no launch ID.
  Rationale: an accepted service waiter can die before spawning; the admission fence prevents an expired fallback from serving. Stop must remain usable with damaged metadata, and reused PIDs do not identify a launch.
  Date/Author: 2026-12-05, user and parent agent.

- Decision: an Unknown systemd outcome with an unreachable manager remains unknown through the existing readiness deadline. Rejected outcomes use an ordinary fallback and fail promptly. No observer acquires a live launch's waiter lock.
  Rationale: probing the lock can make the actual waiter mistake the observer for a duplicate. Cleanup may acquire it only after that launch has ended.
  Date/Author: 2026-12-05, parent agent.


- Decision: key every launch-scoped fact by a per-launch ID: admission, waiter liveness, the daemon's launch, and exit records. Only two locks stay instance-wide: the startup lock (one client launching at a time) and the controller store lock (one daemon serving at a time).
  Rationale: across five review rounds, every finding against the earlier designs came from an instance-wide waiter lock that waiters of different launches contended for. Only waiters of the same launch are real duplicates.
  Date/Author: 2026-12-05, user and parent agent.

- Decision: the daemon's own check at the store lock is the single fence against late launches. Waiters do not check admission themselves.
  Rationale: the store lock already serializes daemons. A check placed there is ordered after any stop by construction, whereas a waiter-side check leaves a window between checking and spawning.
  Date/Author: 2026-12-05, parent agent.


- Decision: the launcher pre-creates each admission and waiter file. Waiters open their own file without creating it; missing means the launch was cleaned up. Under the startup lock, cleanup removes admission files without locking them, but removes a waiter file only while holding its lock; a live waiter remains discoverable.
  Rationale: unlinking a live waiter lock permits another inode for the same launch, and locking an admission file can make an expired launch appear live.
  Date/Author: 2026-12-04, parent agent.

- Decision: the sidecar contains both daemon PID and launch ID. Stop waits only when the PID matches daemon.json; it leaves a mismatched predecessor sidecar for the next startup.
  Rationale: an older daemon can follow a crashed newer daemon without replacing its sidecar.
  Date/Author: 2026-12-04, parent agent.


- Decision: records with a launch ID use `launch-<id>.json`; legacy records retain `<pid>.json`. Existing production readers enumerate JSON records and identify processes from their contents.
  Rationale: two launches can reuse a PID, and a late record must not overwrite another launch's record.
  Date/Author: 2026-12-04, parent agent.


## Outcomes & Retrospective

The client now distinguishes rejected and ambiguous service launches, each launch owns its waiter lock and exit identity, and stop waits only for its daemon's waiter. Exit records preserve separate launches even when PIDs are reused. The browser reliability lab and targeted Rust and web checks pass; review and landing remain with the parent. The lab used a temporary explicit instance argument alongside its isolated config and data directories, restored afterward.


## Context and Orientation

Files: `mj-cli/src/daemon.rs` (the client: launch, stop, restart and readiness), `mj-cli/src/daemon/wait_exit.rs` (the waiter), `mj-daemon/src/daemon/process.rs` (`run_daemon_process`, the daemon), `mj-daemon/src/daemon/previous_daemon.rs` (the daemon's report on why the previous daemon is gone), `mj-core/src/daemon_exit.rs` (exit records), `mj-core/src/config/layout.rs` (data directory paths), `mj-core/src/file_lock.rs` (`FileLock`, the standard-library file lock used for every lock here), and `mj-cli/tests/daemon_startup.rs` (integration tests).

How a host daemon starts on Linux (`launch_daemon`). The client holds the startup lock. With a live systemd user manager, it starts the waiter as a transient user service (`launch_waiter_service_with_timeouts`), and the waiter runs the daemon in a scope. Without one, it spawns the waiter detached. If `systemd-run` fails, the client asks systemd for the unit's state. If the manager is unreachable, the client launches a detached fallback anyway, because systemd may have accepted the unit and the client cannot tell. Today that path also runs when systemd says the unit was not accepted, which is a defect. The daemon exits with code 75 if it loses the store lock to another daemon.

The current branch (`.mj/worktrees/reliability-fix`) already has the following pieces:

- the test-label fix, `041dbe948`;
- a per-launch admission lock, `daemon-launches/launch-<id>.lock`, which the client holds under the startup lock through readiness;
- the daemon's hidden `--launch-id`, checked at the store lock: if the launch has ended, the daemon exits 76 and no exit record is written;
- cleanup of stale launch files.

It also has an instance-wide waiter lock (`daemon_waiter_lock`), which this plan removes.


## Plan of Work

Milestone 1, outcome classification. Make `launch_waiter_service_with_timeouts` return one of three outcomes:

- Accepted, with the unit and an optional PID;
- Rejected, with the reason, when the state query positively reports that systemd did not accept the unit;
- Unknown, with the unit, when the manager is unreachable, or when the acknowledgement is ambiguous although the manager is reachable.

Rejected leads to an ordinary detached launch with `racing_owner = false`, so a fallback that fails at once is reported at once. Only Unknown with an unreachable manager leads to the detached fallback with `racing_owner = true`. An ambiguous acknowledgement keeps today's "wait for the owner" behaviour. The systemd waiter and the fallback waiter of one launch receive the same launch ID.

Milestone 2, per-launch waiter liveness.

- Remove the instance-wide waiter lock.
- Each waiter holds `daemon-launches/launch-<id>.waiter.lock` for its whole life. A same-launch fallback waits for the lock and takes over if the service waiter dies.
- The daemon writes its launch ID to a sidecar file, `daemon-launch` in the data directory, owner-only and written atomically, right after it passes the store-lock check. It removes the file at clean shutdown. The file is not part of `daemon.json` (see `Surprises & Discoveries`).
- Stop reads the sidecar before it stops the daemon. Once the daemon has released the store, stop waits on that launch's waiter lock: cancellable, with the existing PID notice, still holding the startup lock and with no timeout. If there is no sidecar (an older daemon), stop does not wait, which is today's behaviour.
- The start path no longer waits for any waiter, because launches no longer share a lock. Restart is stop followed by start.
- A late launcher from an ended launch takes its own waiter lock, spawns its daemon, and that daemon exits 76 at the store-lock check. The waiter propagates the exit without writing a record.
- Containers keep the existing engine probe (`probe_container_daemon`).
- Keep stale-file cleanup under the startup lock without acquiring the locks being cleaned.

Milestone 3, attributable exit records. Add `launch_id: Option<String>` to `DaemonExitRecord`, written by waiters that have one. In `previous_daemon.rs`, a record from another launch is attributed to that launch, and a record written late by the previous waiter is attributed correctly the next time it is read. The successor does not wait for it.


## Concrete Steps

Work in `/home/jonathan/Projects/mjolnir/.mj/clones/060f5cdf7531dc1e98cc1a6fe68ea78e/.mj/worktrees/reliability-fix` on top of its current HEAD. `cargo` is the mbx shim; do not set `CARGO_TARGET_DIR` and do not use `--release`. Every daemon started by a test or the lab uses an isolated `--instance`.

    cargo test -p brokk-mjolnir --test daemon_startup daemon_stop
    cargo test -p brokk-mjolnir --test daemon_startup daemon_startup
    cargo test -p brokk-mjolnir --test daemon_startup losing_the_daemon_store_lock_exits_with_75_and_writes_no_exit_record
    cargo test -p brokk-mj-daemon previous_daemon
    cargo clippy -p brokk-mjolnir -p brokk-mj-daemon -p brokk-mj-core --all-targets -- -D warnings
    tests/e2e/run-browser-reliability.sh --seed 700001 ./target/debug/mj

Check the test counts after every filtered run; a filter that matches nothing still reports success.


## Validation and Acceptance

Each of the following must pass:

- The existing exit-75 test, unchanged: its second waiter belongs to a different launch, so it spawns, loses the store lock and exits 75.
- A waiter from an expired launch cannot block the current launch: two launch IDs, and the current daemon serves.
- A fallback waiter takes over when the same launch's service waiter dies before spawning.
- A Rejected service outcome whose detached fallback fails at once is reported as a failure at once, not after the five-minute readiness deadline.
- Stop waits for the stopped daemon's waiter. With the waiter paused, stop prints its notice and has not exited (`try_wait`); once the waiter is released, stop exits.
- A launcher that arrives late after stop is superseded and writes no exit record.
- The SIGKILL case: the launching client is killed, and a delayed daemon is superseded.
- `previous_daemon` attributes records by launch ID.
- The reliability lab passes with seed 700001 and one other seed, with no leftover processes.


## Idempotence and Recovery

Launch files live under `daemon-launches/`, which data migration skips. A leftover file that no process holds is harmless and is removed on the next start. All steps can be repeated.


## Artifacts and Notes

Review history of the earlier designs: process-table inference (three rounds), an instance waiter lock (one round), non-queuing waiters with per-launch admission (one round). In each, the findings were cross-launch interference or orderings between the systemd launcher and the fallback.


## Interfaces and Dependencies

No new crates. Uses `mj_core::file_lock::FileLock`. New path helpers in `DataLayout`: `daemon_launch_waiter_lock(id)` and `daemon_launch_sidecar()`. `DaemonExitRecord` gains `launch_id: Option<String>`. `launch_waiter_service_with_timeouts` returns an enum, `WaiterServiceOutcome { Accepted { unit, pid }, Rejected { reason }, Unknown { unit, manager_reachable } }`.
