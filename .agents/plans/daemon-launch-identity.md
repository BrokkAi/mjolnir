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
- [x] (2026-12-05) Review round 7 found three defects: forced stop hangs on a hung daemon, stop follows a stale sidecar through a reused PID, and a queued same-launch fallback outlives stop. The user chose a structural fix through a checked model over fixing the findings one at a time (Milestone 4).
- [x] (2026-12-05) Milestone 4, part A: per-role decision functions and Stateright model committed at `c571baf9e` (21 tests, 9 mutants, 19.32s; no-fallback `Unknown` + ordered `unlink -> store_fence` barrier chosen and verified).
- [x] (2026-12-05) Milestone 4, part A: per-role decision functions and Stateright model committed at `c571baf9e` (21 tests, 9 mutants, 19.32s; no-fallback `Unknown` + ordered `unlink -> store_fence` barrier chosen and verified).
- [x] (2026-12-05) Milestone 4, part B: production wired to `mj-core/src/daemon_launch.rs`, `DaemonAction::LaunchIdentity`, `racing_owner` and waiter-lock queueing deleted, ordered `unlink -> store_fence` barriers wired, pre-commit cancellation unified via boxed `run_cancellable`, waiter lock held atomically until exit, and per-launch `log_file` recorded on `DaemonLaunch` and `DaemonExitRecord` (`b334e9d2b`).
- [x] (2026-12-05) Parent review and landing: landed on `origin/master` at `19e6393c3` (baseline set through `b334e9d2b`; `nightly.yml` dispatched). Follow-up #1766 tracks metadata-absent concurrent self-shutdown waiter wait.


## Surprises & Discoveries

- Observation: `DaemonMetadata` (`mj-client/src/daemon.rs:133`) is `#[serde(deny_unknown_fields)]`. Newer per-start facts (`instance_id`, `placement`) are `#[serde(skip)]` on disk so that older clients can still read `daemon.json`. A launch ID therefore cannot be added to `daemon.json`.
- Observation: `DaemonExitRecord` (`mj-core/src/daemon_exit.rs:24`) does not deny unknown fields, so an optional field there is compatible with older readers.
- Observation: `DaemonIdentity` (`mj-client/src/daemon.rs:279`) is also `#[serde(deny_unknown_fields)]`. A daemon cannot add its launch ID to the identity reply without breaking older clients; the ID needs a request that older clients never send.
- Observation: the store lock is non-blocking. `ControllerStoreGuard::acquire_at` (`mj-controller/src/controller.rs`) returns at once when another daemon holds it, and that daemon exits 75. A daemon that is about to be fenced still holds the store lock briefly, so it can make a legitimate daemon exit 75.


## Decision Log

- Decision: downgrading Mjolnir to an older release is unsupported (enshrined in `README.md` and `AGENTS.md`). Do not add sidecar-to-metadata incarnation complexity solely to guard crash-report diagnostics against manually running a pre-sidecar binary after a newer daemon crashes.
  Rationale: user ruling at Round 27 check-in (2026-12-05).
  Date/Author: 2026-12-05, user and parent agent.

- Decision: delete the racing detached fallback on `Unknown` systemd outcomes altogether (chosen design after Milestone 4 Part A). Collapse `UnknownReachable` and `UnknownUnreachable` into a single `Unknown` outcome that never spawns a second waiter: wait for daemon readiness while re-querying systemd with backoff; if systemd actually accepted the unit, daemon readiness succeeds even if D-Bus stays down; if systemd confirms the unit is gone, fail promptly; if the manager stays unreachable and no daemon becomes ready, fail visibly at the existing unconditional `START_TIMEOUT`. Keep `Rejected -> StartDetached` (zero race because systemd positively confirmed no unit exists), per-launch admission locks checked at the store lock, and stop asking the daemon directly for its launch ID.
  Rationale: Part A's composed model showed that `Supersede` loses `launch_succeeds` to a store-lock race unless guarded by an extra lock, while `Ask again` and `Supersede` both rely on unconditional `START_TIMEOUT` for detached-waiter PID reuse. Deleting the racing `Unknown` fallback eliminates two-waiter races by construction, adds zero new locks, deletes `racing_owner` and waiter-lock queueing, and trades only a visible retry error on the rare path where D-Bus drops mid-`systemd-run` without accepting the unit.
  Date/Author: 2026-12-05, user and parent agent.

- Decision: stop fixing launch findings one at a time. Write each participant's decisions as a pure function and check their composition with Stateright before changing production further (Milestone 4).
  Rationale: all three round-7 findings are stop inferring a launch's state from five artifacts with different writers (admission lock, waiter lock, sidecar, `daemon.json`, exit record), observed at one moment. Rounds 5 to 7 oscillated because the waiter lock means both "a waiter is alive" and "the waiter has finished": a fallback that exits on contention loses the launch when the service waiter dies before spawning, and a fallback that queues outlives stop. The relay and mailbox work showed that a checked model finds these orderings before review does.
  Date/Author: 2026-12-05, user and parent agent.

- Decision (to be confirmed by the model): stop learns the stopped daemon's launch from the daemon itself rather than by matching the sidecar's PID to `daemon.json`; stop waits for a waiter only after the daemon has exited; each launch has exactly one waiter.
  Rationale: one owner per fact. A PID does not identify a process incarnation. A wait that starts before the daemon has exited has no event that ends it when the daemon ignores SIGTERM. A launch with one waiter has no take-over to coordinate.
  Date/Author: 2026-12-05, parent agent.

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

Landed on `origin/master` at `19e6393c3` (reviewed commit `b334e9d2b`; `nightly.yml` dispatched). Each daemon launch is keyed by a per-launch identity across admission, waiter lock, launch sidecar, exit records, and per-launch log filenames (`log_file`). `mj-core/src/daemon_launch.rs` owns the per-role decision functions checked by Stateright (21 tests, 9 mutants), `racing_owner` and waiter-lock queueing are deleted, pre-commit cancellation is unified via boxed `run_cancellable`, and `wait_exit` holds its lock atomically until process exit. Metadata-absent concurrent self-shutdown waiter waits are tracked in #1766; downgrades to older releases are explicitly unsupported (`README.md`, `AGENTS.md`).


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

Milestone 4, the launch protocol as checked state machines. Added after review round 7; see the Decision Log.

The launch protocol is distributed: the launching client, up to two waiters, the daemon and stop are separate processes that coordinate through file locks and files. So there is no single `step` over one state. Instead, each role gets a pure decision function that takes that role's observations and returns its next action. Production calls those functions, and a Stateright model composes them with a model of the shared environment.

Part A, the model, comes first and changes no production behaviour.

Add `mj-core/src/daemon_launch.rs` with one public decision function, or small state machine, per role:

- the launch client, after the systemd outcome and while waiting for readiness;
- the waiter, when it starts and when its daemon exits;
- the daemon, at the store-lock fence;
- stop, through asking the daemon, draining, forcing and waiting for the waiter.

Add the test-only `mj-core/src/daemon_launch/model.rs`, following `mj-core/src/relay/dispatch_machine/model.rs`, `mj-core/src/mailbox/delivery_machine.rs` and the helpers in `mj-core/src/model_check.rs`. The environment it models:

- the startup lock, per-launch admission locks and files, per-launch waiter locks and files, and the non-blocking store lock (the loser exits 75);
- live and dead processes;
- the systemd user manager: what it actually decided, the reply the client received, and whether it is reachable;
- `daemon.json` and the sidecar;
- PIDs drawn from a small pool so that they can be reused.

Faults, each at most once per execution:

- a lost systemd reply;
- an unreachable manager, which may become reachable again;
- systemd starting an accepted unit at any later point, including after stop has returned;
- a waiter dying before it spawns its daemon, and a waiter dying after it has spawned it;
- SIGKILL of the launching client;
- a daemon that ignores SIGTERM;
- a daemon crash that leaves `daemon.json` and the sidecar behind;
- PID reuse.

Bounds: one launching client, a second client after a SIGKILL, one stop, and at most three launch IDs.

Properties:

- One server: at most one daemon serves at a time.
- Fence: a daemon serves only if its launch's admission was held by the live client launching it when the daemon passed the store-lock check.
- Own launch: stop never waits on a waiter of a launch other than the daemon it stopped.
- Launches are independent: in every state, no process acting for one launch (its waiter, its daemon, or stop acting for the daemon it stopped) is blocked on a waiter lock or admission lock that belongs to another launch. The two instance-wide locks are exempt by design: the startup lock, which serializes clients, and the store lock, which never blocks. This is a safety property checked in each state, so it does not depend on whether the other launch's process eventually exits. "Own launch" above is its case for stop.
- Truthful stop: stop returns one of three results, and each must be true when stop returns.
  - "Stopped": the daemon has exited, and no waiter of its launch that started before stop returned is still alive.
  - "Stopped, exit waiter not confirmed": the daemon has exited, but it never answered stop's launch request, so stop cannot tell which waiter to wait for. This result is allowed only when the daemon did not answer. Stop exits successfully and prints a notice, because the daemon is stopped and the waiter has nothing left to do except record the exit. Making this a failure would make `mj daemon restart` fail after a successful forced stop.
  - "Still running": the daemon is still running after a forced signal. Stop reports the PID.
- Late waiters are harmless: a waiter of an ended launch never leads to a serving daemon. No design can stop the systemd manager from starting an accepted unit after stop has returned; this property is the guarantee that remains.
- No livelock: `model_check::assert_acyclic`.
- Everyone settles: in every terminal state, a started stop has returned, a live client has reported ready or failed, and no waiter is blocked. Use `always(!is_terminal || settled)`. The readiness deadline is enabled only while the outcome is truly unknowable to the client: its latest unit-state query gave no definite answer, and it has no waiter it can observe directly. "No definite answer" covers every reason, not only an unreachable manager: a timed-out query, malformed output, or a state the client does not recognise (`query_service_state_with_timeout` returning `Ok(None)`). Re-querying and getting the same unknown answer leaves the state unchanged, so the model does not represent it as an action. The production readiness deadline is the progress assumption that ends that wait. Any other wait the client cannot leave is then reported as unsettled.
- Launch succeeds: in every terminal state, a live client has reported ready, unless a fault hit a process that the client knowingly relies on. Those processes are:
  - the client itself;
  - a waiter the client spawned itself;
  - a systemd waiter whose acceptance systemd confirmed to the client (an Accepted outcome);
  - a daemon started by one of those waiters.

  Faults anywhere else must not prevent success: a lost systemd reply, an unreachable manager, a late systemd start, and any fault on a systemd waiter whose acceptance the client never learned, or on that waiter's daemon. A daemon that a fenced or late launch starts, and that holds the store lock briefly, is such a fault source too. If it makes the client's own daemon exit 75, that is a violation.

  A policy can fail this property by design. For example, Ask again fails it when the manager never answers and systemd had not in fact accepted the unit. Report such a failure with its trace as a result for that policy; it is not a reason to stop.

Candidate policies for an Unknown outcome with an unreachable manager, compared in the model:

- Supersede: end launch A and start launch B with a detached waiter, so each launch has one waiter.
- Ask again: keep waiting for A's readiness while re-querying the unit's state with backoff. Start launch B only after the manager says A's unit is gone, and fail at the readiness deadline if the manager never answers.
- Today's design, a second waiter for A that queues on A's waiter lock, kept as a mutant.

Stop asks the daemon for its launch. The model treats this as one request that the daemon answers with its launch ID, or does not answer at all. Part B chooses the request, because `DaemonIdentity` cannot carry it (see Surprises & Discoveries). Stop waits for a waiter only after it has observed the daemon's exit. After a forced signal that the daemon ignores, stop returns and reports the daemon's PID as still running.

Each mutant reintroduces one earlier finding and names the property that catches it:

- round 7: stop waits for the waiter after a forced signal that a hung daemon ignored;
- round 7: stop identifies the launch by matching a stale sidecar to a reused PID;
- round 7: a same-launch fallback that queues on the waiter lock;
- round 6: a same-launch fallback that exits on contention, with the service waiter dying before it spawns;
- round 4: one instance-wide waiter lock shared by all launches;
- the waiter checking admission before spawning, instead of the daemon checking at the store lock.

Part A ends with a report covering:

- which candidate policy satisfies every property;
- counterexample traces for every property that fails;
- each mutant's catching property;
- state counts and run times.

The parent then chooses the design and records the choice here.

Part B: production calls the decision functions in `mj_core::daemon_launch` across the client (`launch_daemon`, `wait_for_ready_daemon`), the waiter (`wait_exit.rs`), the daemon fence (`run_daemon_process`), and stop (`stop_daemon`). Concrete wiring chosen after Part A (`c571baf9e`):

- **Dedicated launch-ID query:** add `DaemonAction::LaunchIdentity` -> `DaemonReply::LaunchIdentity(Option<String>)` in `mj-client` and `mj-daemon` (leaving `DaemonIdentity` untouched for older clients). Stop asks the daemon directly before stopping and never reads the `daemon-launch` sidecar (the sidecar remains only for `previous_daemon` crash attribution).
- **No racing fallback on `Unknown`:** collapse `WaiterServiceOutcome::Unknown` to one variant without `manager_reachable`; delete `racing_owner`, same-launch detached fallback on `Unknown`, and waiter-lock blocking/queueing (`wait_exit.rs` uses non-blocking `try_lock` via `waiter_at_start`).
- **Ordered two-step barrier with `store_fence`:** add `DataLayout::daemon_store_fence_lock()` (alongside `daemon_startup_lock`). Under `store_fence`, `run_daemon_process` opens `launch-<id>.lock` by path and checks admission before `ControllerStoreGuard::acquire()`, then reopens by path and rechecks after acquiring `store_lock` (releasing `store_lock` before `store_fence` on exit 76). Under `startup_lock`, both client preflight and stop unlink stale `launch-*.lock` admission files first (without locking them and without touching `*.waiter.lock`), then probe `store_lock` under `store_fence` (releasing `store_lock` before `store_fence`).
- **Truthful stop:** wait for the daemon process itself to exit before waiting on its launch's waiter lock; on `StillRunning` after a forced signal (or when absent-stop's bounded wait expires with `store_lock` still held without `daemon.json`), report still running and never wait on a waiter; when the daemon exited without answering `LaunchIdentity`, report stopped with the unconfirmed-waiter notice (whereas `LaunchIdentity(None)` is a manual daemon with no waiter); if `DaemonRelease::Replaced` happens during `stop`, loop back to stop the replacement daemon instead of returning success.

The existing stop, startup, exit-75, previous-daemon, `daemon_launch` model, and browser reliability lab tests (seeds 700001 and 700002) are Part B's acceptance.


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
- `cargo test -p brokk-mj-core daemon_launch` runs the launch model. Every property holds for the chosen policy, and each mutant fails with its named property.


## Idempotence and Recovery

Launch files live under `daemon-launches/`, which data migration skips. A leftover file that no process holds is harmless and is removed on the next start. All steps can be repeated.


## Artifacts and Notes

Review history of the earlier designs: process-table inference (three rounds), an instance waiter lock (one round), non-queuing waiters with per-launch admission (one round). In each, the findings were cross-launch interference or orderings between the systemd launcher and the fallback.


## Interfaces and Dependencies

No new crates. Uses `mj_core::file_lock::FileLock`. Milestone 4 adds the module `mj_core::daemon_launch`, which holds the per-role decision functions, and its test-only model. New path helpers in `DataLayout`: `daemon_launch_waiter_lock(id)` and `daemon_launch_sidecar()`. `DaemonExitRecord` gains `launch_id: Option<String>`. `launch_waiter_service_with_timeouts` returns an enum, `WaiterServiceOutcome { Accepted { unit, pid }, Rejected { reason }, Unknown { unit, manager_reachable } }`.


## Revision notes

- 2026-12-05: added Milestone 4 after review round 7, at the user's request for a structural fix instead of three separate patches. It also adds two decisions, two discoveries (`DaemonIdentity` rejects unknown fields; the store lock is non-blocking), new progress entries and the model's acceptance check. The earlier decision that a same-launch fallback queues is now under test as a mutant and will be replaced if the model confirms the one-waiter design.
- 2026-12-05: redefined "Launch succeeds". As first written, a crash of the client's own daemon violated it (found by the Part A implementer before any code was written). It now names the processes the client relies on, and states that a policy failing it by design is a result to report. The worktree now merges origin/master, so the relay steering model referenced above is present.
- 2026-12-05: Truthful stop now has a third result, "stopped, exit waiter not confirmed", for a daemon that exits on a forced signal without having answered the launch request. Raised by the Part A implementer.
- 2026-12-05: "Everyone settles" now treats any unit-state query without a definite answer as unknowable, not only one against an unreachable manager. Raised by the Part A implementer: `query_service_state_with_timeout` can return `Ok(None)` while the manager is reachable.
- 2026-12-05: added "Launches are independent" as a per-state safety property, so the mutant with one instance-wide waiter lock is caught without assuming that an old waiter is delayed forever. Raised by the Part A implementer; the Purpose already promised that launches never block each other.
