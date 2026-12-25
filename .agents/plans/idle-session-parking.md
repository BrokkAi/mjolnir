# Park idle top-level sessions


This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. Maintain it in accordance with `.agents/PLANS.md`. It replaces the plan on the remote branch `idle-toplevel-autopark`, which was never merged (issue #2145). That branch is a source of code to reuse, not a base to merge.


## Purpose / Big Picture


Every open Mjolnir session keeps about 150 MiB of processes alive (the agent program, its protocol bridge, the session's worker and several helper processes) even when nobody has used it for days. On 2026-12-23 one host had 423 live Claude sessions, 316 of them finished evaluation sessions, holding about 75 GiB. The kernel ran out of memory and the host had to be rebooted, and on reboot every session's processes started again.

After this change, Mjolnir asks the agent of a session that has been idle for a set time (50 minutes by default) whether it is finished. If the agent says so, the session is parked. Its processes stop, and nothing else changes: it stays in the session list, keeps its unread alerts and unsent draft, and can be opened and read. Sending a prompt, opening a terminal in it, or receiving a message that calls for a turn starts it again within a few seconds. Parked sessions stay parked across a daemon restart or a host reboot.

To see it working, set `idle_park_after_minutes = 1` under `[advanced]` in an isolated instance's `config.toml`, create a session, let its turn finish, and wait three minutes. `mj --instance <name> list` shows it as `parked` and `ps` shows no process for it. Open it in the dashboard: the conversation is there and still no process runs. Send a prompt: the session runs and answers.


## Terms


The daemon is the one background process per Mjolnir instance that owns the database and all session records (`go/internal/daemon`). A worker is the process Mjolnir runs per session (`mj-worker`, staged as `hel` in the session's worker directory) that runs the agent program and records the conversation; its code is `go/internal/worker`. The relay is the worker's journal and the request protocol between daemon and worker; requests are versioned by a relay protocol number in `go/internal/core/relay.go`. The relay writer is the single goroutine through which every change to the worker's state goes, so two decisions made on it cannot interleave. A barrier is a mark the daemon asks the worker to hold; while it is held the worker starts no new turn, terminal, monitor or scheduled wakeup. A harness is an agent program such as Claude Code or Codex.

A sub-agent is a session another session started; a top-level session is one a person or script started. Parked is an existing session state (`core.SessionStateParked`): the record is active and visible, but no worker runs. Until now only sub-agents are parked. Unparking starts the worker again in place. The outbox is the daemon's table of messages waiting to be delivered to sessions; each row has a `wake` flag (it calls for a turn) and an `unpark` flag (it may start a parked session).

The Activity feed is the daemon's stored, ordered list of things a person should see (`activity_feed_entries`), with one read position (`activity_read_frontier`). Its code is `go/internal/daemon/daemon_activity_feed.go` and `go/internal/store/database_activity_frontier.go`.


## Progress


- [x] (2026-12-23 21:35Z) Milestone 1 implemented and committed as d17e29e1b1: a pending wakeup or cron job refuses a worker stop nobody asked for.
- [x] (2026-12-23 21:45Z) Read-only research into alerts, idle reservation and wake paths on master 773c637624.
- [x] (2026-12-23) Milestone 1 reviewed. One finding declined: a worker from before the change still loses its timers on the automatic replacement that installs it, because it reports them nowhere.
- [x] (2026-12-23) Milestone 2 reviewed and on master as 1c61894792: worker reservation for parking, relay protocol 129, exact process start times on Windows and macOS, one check instead of two. One finding declined: programs started while the agent session is still opening count as the agent program's own. The Go run on Linux passed; the macOS and Windows runs were still going when this was written.
- [x] (2026-12-23) Milestone 3 reviewed and on master as ab2b4d9283. One finding declined: the wake path could not start a top-level session yet, which was unreachable until Milestone 4.
- [x] (2026-12-23) Milestone 4 reviewed and on master as 10499aac8f: parking, waking, the setting and the sweep that asks and parks; still off by default. Findings declined: `mj prompt` gives a start 60 seconds, as for every start; the startup queue checks images with the started agent; a queue that a handoff refuses was said to stop, but it tries again by itself.
- [x] (2026-12-23) Milestone 4b reviewed and on master as fb447820b1: the question to the agent and the `park` tool, relay protocol 130. The session lists show what an idle session waits for since 4336222853 (issue #2243). Findings declined: a reply that is on screen when the question runs can hide the reason in the desktop app until it is dismissed.
- [x] (2026-12-23) Milestone 5 reviewed and on master as cd866fd551: Settings row, documentation and parking on by default after 50 minutes; the dashboard and the web viewer came before as a93b78756e. The script that measured the agents' answers is not part of the repository (see the Decision Log).
- [x] (2026-12-23) Milestone 6 reviewed and on master as 65ea9a474f: a session past the limit that has no worker, or whose worker is due for an automatic upgrade, is parked instead of started. Six review rounds; the owner chose at the check-ins to read the dead worker's journal and to check its idle time. On Windows the first upgrade still starts idle Claude sessions (issue #2259).
- [x] (2026-12-23) Milestone 7: end-to-end proof in an isolated instance with real Claude and Codex sessions, including the dashboard, the web viewer, an imitated reboot and an upgrade; repeated on the code of Milestone 6. Claude passed 34 of 34 checks. Codex passed 34 of 34 on the version before the last and 32 of 34 on the last: one session was started after the imitated reboot, as intended, because its worker had written two events that the daemon, stopped one second after the turn, had not read.


## Surprises & Discoveries


- Observation: relay protocol 120, which the old branch used to mean "supports idle parking", now means `RelayKeepS3Protocol`. Master is at 128. Reusing the branch's gate would treat workers that cannot park as able to.
  Evidence: `go/internal/core/relay.go`, the constants from `RelayCrashReportsProtocol` (119) to `RelayLastReplyIDProtocol` (128).

- Observation: none of master's idle checks (sub-agent park, automatic worker upgrade, Suspend, Move) looks for a detached process, such as a training job the agent started with `nohup`. Stopping the worker kills such a process on Linux.
  Evidence: `core.IdleFor` reads only tracked commands; `WorkLiveness` is stored beside it and never consulted; `go/internal/worker/worker_stop_posix.go` signals descendants.

- Observation: sub-agent parking already survives a failure after the worker stops. Until the one transaction that records Parked, the record says Running, and ordinary dead-worker recovery starts the worker again.
  Evidence: `go/internal/controller/controller_subagent_park.go` (stop, native ID, then `SaveParkedSubagentSession`), `recoveryEligible` in `go/internal/sessionruntime/session_manager_actor.go`.

- Observation: the Activity feed keeps a reply alert or question of a session whose worker is gone, in order, across a daemon restart. What a parked session loses on master is the badge in the session list, the Work Complete notice, and the transcript tail, because those read the live worker view.
  Evidence: throwaway tests in the research run (`TestParkAlertProbe`, `TestParkReplayProbe`); `activityResolved` and `installRelaySessions`.

- Observation: a host that is removed from the configuration marks its sessions lost in a transaction that expects every parked session to be a sub-agent. For a parked top-level session it updates no row and rolls back.
  Evidence: `suppressParkedHostLossWith` in `go/internal/store/database_sessions.go`.

- Observation: `last_activity_at_ms` moves on maintenance, so it does not say when a session was last used. The finished evaluation sessions last spoke on 2026-12-20 and carried a last activity of 2026-12-23.
  Evidence: query of the `s58-judge` instance's `materialized_sessions`.

- Observation: only for Codex does the worker see all pending work. Claude, Kimi, Muse and Antigravity have schedulers of their own that it cannot see. For OpenCode, DSH, Grok, Copilot, Vibe and Muse it knows only the terminals Mjolnir opened, and an agent that reports nothing counts as idle.
  Evidence: `backgroundWorkPolicyFor` in `go/internal/worker/worker_runtime_unix.go`, `replacementProviderBlocker` in `go/internal/core/activity.go`, `UtilMcpCapabilitiesForLaunch` in `go/internal/core/util_mcp.go`. Issue #2222.

- Observation: Claude's `CronCreate` writes a job to `.claude/scheduled_tasks.json` when it is created with `durable: true`, and such a job survives a restart. Other jobs are held in memory only.
  Evidence: `CronCreateInput` in the pinned `claude-agent-sdk/sdk-tools.d.ts`.

- Observation: a detached job survives an in-place restart of the agent program and was then counted as the program's own, because it is older than the new ready time.
  Evidence: the probe of the Milestone 2 work: running=1 and refused before the restart, running=0 and granted after it.

- Observation: agent programs do not start helpers late in practice. Of 107 Claude and 14 Codex sessions live on one host, the only processes started more than 45 seconds after the agent were test runs and a training job.
  Evidence: a listing of `/proc` on 2026-12-23.

- Observation: `TestUtilMcpSocketTimersSessionCronAndMonitorPipes` misses its 10-second limit under the race detector with this host at a load average near 80, on unmodified master as well.
  Evidence: three runs each on 773c637624 and on the change.

- Observation: `ps` on macOS reports process ages in whole seconds, so a helper the agent starts within a second of being ready could not be told from work and would have kept its session running for good. The kernel reports exact start times (`kern.proc.all`), which Mjolnir already read for CPU use.
  Evidence: review round 3 of Milestone 2; `work_facts_macos_darwin.go`.

- Observation: once the worker holds its barrier it answers no Antigravity refresh, so a second check that asks for one always refuses.
  Evidence: `onAntigravityRefresh` in `worker_runtime_unix_dispatch.go`, and `parkScanBlocker`; review round 5 of Milestone 2.

- Observation: a worker stop signals the process group of every descendant, so on a system that hides a process's session marker it can end a job that has left the process tree. The scan did not count such a job.
  Evidence: `stopSignalTree` in `go/internal/worker/worker_stop_posix.go`; review round 6 of Milestone 2; `TestAJobLeftInTheBridgesGroupIsWorkWithoutAParentOrAMarker`.

- Observation: fencing an EC2 Spot host reserves its top-level sessions under the same operation kind as a park. A rule that hides parks from clients hid the fence as well.
  Evidence: `reserveFenceGroup` in `go/internal/daemon/daemon_lifecycle.go`; review round 3 of the display change.

- Observation: the sweep runs once a minute, so with a limit of one minute a finished session was asked after about two minutes and parked after about three. A prompt to a parked session was answered in 5 to 7 seconds; opening a terminal took 3.
  Evidence: walk-through with real Claude and Codex sessions on 2026-12-23.

- Observation: five finished sessions and their daemon used 48 processes and 1,479 MiB with Claude, 49 processes and 1,885 MiB with Codex. Parked, Codex left 3 processes and 122 MiB. Claude left 12 processes and 390 MiB, because one of the five ran a detached `sleep` and was rightly kept.
  Evidence: the same walk-through; proportional memory from `/proc/<pid>/smaps_rollup`.

- Observation: Claude Code's own timer (`CronCreate`) is invisible to Mjolnir. Only the question protects it. Claude named the timer in 7 of 7 sessions. Codex set its timer with mj-util, which the worker counts, so it was never asked.
  Evidence: the measurement with real agents, sessions that had set a timer.

- Observation: no session was parked wrongly in 18 measured ones (13 Claude, 5 Codex; one session each for most situations), and none was kept wrongly. A question to Claude cost about 32,000 cached and 200 to 400 new input tokens, or about 100,000 to 140,000 cached and 700 to 1,400 new ones when it answered with the tool. Codex used 2,000 to 7,000 new and 16,000 to 21,000 cached ones.
  Evidence: the measurement with real agents on 2026-12-23.

- Observation: Codex keeps its turn open while a native sub-agent works, so such a session is never idle. The script reports that situation as not measured.
  Evidence: the session stayed in its first turn for the ten minutes the script waits.

- Observation: a job that Codex starts with `nohup setsid` inside its sandbox ends together with the command, so there is nothing a park could lose. Without the sandbox the job survives, and the worker's scan counts it.
  Evidence: `codex sandbox` with `workspace-write` and with `danger-full-access`.

- Observation: Claude could not read the reply of the `park` tool. Mjolnir's tool server sent a plain sentence as `structuredContent`, which the protocol allows only for objects, and Claude Code rejected the whole result. The answer had been recorded, so every session was kept or parked rightly and the measurement showed nothing, but Claude called the tool twice and told the user that its timer might be lost. A sentence is now sent as plain text, for all of Mjolnir's tools. The measurement script also prints what each agent wrote last.
  Evidence: 7 of 7 `timer` sessions before the fix; after it, Claude `timer` 2 of 2 and `told` 2 of 2 and Codex `told` 1 of 1 without doubt in the last reply, for 69,000 to 104,000 cached and 398 to 832 new input tokens.

- Observation: a daemon that was shutting down could not stop the park of a top-level session. Master gave the park of a sub-agent a deadline and a stop signal while this work was in review; the top-level park ran outside that. It now runs on the same executor.
  Evidence: `TestShutdownInterruptsAStopThatHangsAndLeavesItToTheNextDaemon`, which hangs for the top-level session without the change.

- Observation: the Activity feed has no completion row for a plain finished turn; the turn is stored as completed work, and only updates and questions the worker graded get a row of their own. A check for "the last turn is in the feed" therefore refused every dead worker's session, and the unit tests had built the missing row by hand. The walk-through with real agents showed it. The park now compares the dead worker's own unread notices with the feed.
  Evidence: `walk4` with Claude and Codex: 18 agents started after an imitated reboot, and in the daemon's log the same refusal for every session.

- Observation: a very long idle time turned negative. The setting takes up to 4294967295 minutes and a Go duration ends at 292 years, so such a value parked every session at the next look. `IdleParkLimit` stops at the longest duration.
  Evidence: review round 1 of the last step; the last case of `TestNumericSettingsRoundTripUseTheirDefaultAndRefuseText`.

- Observation: the test of the sweep failed on the Windows lane and in 9 of 40 runs on a loaded Linux host. Its stand-in worker does not report changes, so the daemon learned of the end of a question at its own next sync, up to ten seconds later. Real workers report at once. The test now asks for the sync, and it tries a refused park again as the sweep does.
  Evidence: 60 of 60 runs pass, 12 at a time.


## Decision Log


- Decision: park, not suspend. Rationale: the owner leaves sessions open as reminders to return to them. A parked session stays in the list and wakes on input; a suspended one leaves the list and has to be resumed by hand. Date/Author: 2026-12-23, owner.

- Decision: rebuild on master and take code from the old branch, rather than merge it. Rationale: 13 non-test Go files conflict, its protocol number collides, and master since gained a stored Activity feed and one shared idle check that replace the parts that failed review. Date/Author: 2026-12-23, owner accepted the recommendation.

- Decision: the stored Activity feed is the only owner of a parked session's alerts. Nothing copies the worker's notification stack into the session record. Rationale: on the branch, two copies and a fallback between them caused about 6 of 10 review findings. Date/Author: 2026-12-23, owner accepted the recommendation.

- Decision: parking needs the agent's own word. After 50 idle minutes Mjolnir asks once; the agent calls a `park` tool or the session stays running until it has had another real turn. This replaces the first design, a timer of 240 minutes that relied on the worker's view alone. Rationale: the worker cannot tell "finished" from "waiting" for most agent programs (see Surprises). Parking a waiting session loses work without notice, while leaving a finished one running only costs memory, so silence must mean "keep running". The worker's own checks stay as a second condition, because an agent can forget a job it started. 50 minutes keeps the question inside Claude's one-hour prompt cache. Date/Author: 2026-12-23, owner chose this from three options and left 50 minutes or 4 hours to Claude.

- Decision: silence means park, and "waiting" restarts the clock. If the question's turn ends without `waiting_for`, the session is parked; with it, the session stays running and is asked again after another full interval. This replaces "no answer keeps the session running" and "asked at most once per real turn" in the decision above. A question the agent never got to answer, because its turn failed or was cancelled, is not silence and is asked again after another interval; an agent that has no way to answer is not asked. Rationale: this is how the owner pictures it, and it frees the memory of sessions whose agent ignores the question. The cost is that an agent that waits for its own timer and does not say so loses it, so the question states that silence parks the session, and the answers are measured per agent program before the default is on. Date/Author: 2026-12-23, owner.

- Decision: the question's turn is visible and quiet, not hidden. Rationale: hiding a turn in the session's own conversation touches about a dozen consumers, some of which receive events without a command ID, and it would hide whatever else the agent does in that turn. Keeping it in the transcript needs five small exceptions and hides nothing. Asking in a fork of the conversation was also considered; only some adapters can fork. Date/Author: 2026-12-23, Claude.

- Decision: a session that never had a turn is parked without asking. Rationale: its agent has done nothing that could be pending, and the question would become the first message of an empty conversation. Date/Author: 2026-12-23, Claude.

- Decision: a session past the limit is parked without asking when its worker is already dead, or when Mjolnir is about to replace the worker by an automatic upgrade. Rationale: in both cases the timers inside the agent program are lost anyway, so parking loses nothing more than today, and starting a worker only to ask would cause the mass start this plan is meant to prevent. The exception is a session with saved Claude jobs in `.claude/scheduled_tasks.json`, which a started agent would take up again: it is started as today. Date/Author: 2026-12-23, Claude.

- Decision: one reservation request, not three. `ReserveIdle` gains optional park terms at protocol 129. The branch's reserve, check and confirm requests, and its separate seal, are dropped. Rationale: `ReserveIdle` already serves sub-agent parking and automatic upgrades, is decided on the relay writer, and already has a step that prepares facts off the writer before deciding (the Antigravity inventory). The process scan fits that step. Parking then has the same guarantee as an automatic upgrade, plus the scan. Date/Author: 2026-12-23, Claude.

- Decision: the worker measures idle time, as the time since the later of its own start and the moment it became idle. Rationale: one clock, no skew between hosts, and a session that was just woken is not parked again before a full interval. The interval also restarts when a terminal closes or a monitor or reviewer ends, although the journal does not show it: the question to the agent must not come the moment someone stops using the session. Date/Author: 2026-12-23, Claude.

- Decision: one look at the running programs, not two. The worker lists them once, off the relay writer, and decides once on it; neither the worker nor the daemon repeats the check before the stop, and a repeated request with the same command ID is refused. Rationale: the agent has been asked first, the repeat always refused Antigravity (see Surprises), and the owner sees no need for it. A program that starts between the look and the stop is ended, as it is by a Suspend and by an automatic upgrade today. Date/Author: 2026-12-23, owner.

- Decision: the worker agrees to every park in a last step before its stop (`request_quiesce` with `park`, protocol 132). It refuses if the session did something since the reservation or has an unfinished tool request; otherwise it takes no more work. It does not list programs again. Rationale: storing the session's view can take two minutes, and a request that arrived meanwhile waited unseen until the next wake (issue #2547). The daemon still stops the worker, because the stop finds detached processes through the live worker; a worker whose daemon goes away first runs that stop on itself (on Windows it exits, and its job ends its processes). If the stop fails, recovery restarts or parks the session like any other whose worker died. An upgrade does not ask, so a stuck request cannot block one. An older worker cannot agree: the daemon reads its queue once more and stops it, and a request can still arrive between the two. Date/Author: 2026-12-25, Claude.

- Decision: the scan counts exactly what stopping the worker would end: its descendants, the process groups of those, and processes that carry the session's marker. A process belongs to the agent program if it is the program itself, or if it ran before the session was ready and either sits under the running program or cannot be left over from an earlier start of it. Rationale: a rule stated in terms of the stop cannot miss something the stop reaches. Date/Author: 2026-12-23, Claude.

- Decision: a session past the limit whose worker is dead is parked only when a restart would show nothing new: the worker's journal ends with the last event the daemon stored, its unread notices are in the Activity feed, and the daemon has decided whether the last turn completed the work. Its journal also has to pass the rule for a park without a question, the same one the automatic upgrade applies to its reserved worker (`UnaskedParkBlocker`: the Suspend rule, nothing the agent said it waits for, and idle for the limit by the worker's own clock). Rationale: an earlier version judged on the daemon's stored facts alone, because waking replays the journal; review showed that a `/clear`, a finished reply or a declared wait could then stay unseen for as long as the session is parked. The journal is read without starting anything: a target that is stopped, or a journal that cannot be read, means the worker is started as before. EC2 host replacement is not a caller: its sessions are in Error and have no worker to replace. Date/Author: 2026-12-23, Claude, after review.

- Decision: a session that another operation holds at the moment of the offer is offered again, for an upgrade after 30 seconds. Rationale: a daemon that just started copies every session's project memory, so with a final "no" every upgrade went the old way. Date/Author: 2026-12-23, Claude.

- Decision: fencing an EC2 Spot host gets an operation kind of its own. Clients see it as before; only a real park of a top-level session is hidden, because Work Complete is stored from the same projection before the worker stops. Date/Author: 2026-12-23, Claude.

- Decision: clients learn from an optional `waking_sessions` field of the runtime metadata that a parked session is being started. There is no new wire kind and no protocol change. Rationale: an open dashboard from before the change refuses unknown kinds but tolerates unknown optional fields. Such a dashboard still closes the pane of a session that parks; restarting it cures that. Date/Author: 2026-12-23, Claude.

- Decision: a session with a running non-harness process is never parked, and neither is one whose processes cannot be read. Rationale: parking must never end work. An unreadable process table is "unknown", not "none". Date/Author: 2026-12-23, Claude.

- Decision: a session whose record holds a failure is not parked. Rationale: parking clears or republishes the failure, and its owner has not dealt with it. Date/Author: 2026-12-23, Claude.

- Decision: a reply to the question is neither classified nor announced, also when it asks the person something. Rationale: the owner decided that a reply without `waiting_for` means park, with no second check. The question is a system notice; what the agent asked in its real turn keeps its marks through the question and the park, and announcing the reply would raise the same request again. No agent answered with a new request in 18 measured sessions. Date/Author: 2026-12-23, Claude.

- Decision: when the agent does real work in the question's turn, the turn is an ordinary one from that tool call on: it moves the session in the list, its reply is unread, and an interruption shows. It is still not continued after a worker restart, because a continuation would repeat the question. Date/Author: 2026-12-23, Claude.

- Decision: no filter keeps the question and its answer out of the desktop app's status line. Rationale: two of three review rounds found a case the filter got wrong. A parked session shows "Parked" there, as in the web viewer. Date/Author: 2026-12-23, owner.

- Decision: ship the backend first with the setting absent meaning off, then turn the default on with the display. Rationale: each push can reach users through the nightly release, and a parked session that the dashboard cannot show properly would look broken. Date/Author: 2026-12-23, Claude.

- Decision: an image for a parked session is not checked on the direct path; the agent answers for itself. Rationale: nothing knows what a stopped agent accepts, a check after the start was wrong in two review rounds, and all eight recorded agent programs accept images. The startup queue keeps its older check, which asks the agent that was started and gives a refused prompt back to the draft. Date/Author: 2026-12-23, owner chose this at the check-in after review round 3; the queue's check is Claude's.

- Decision: the script that measured the agents' answers is left out of the repository. Rationale: it was a tool started by hand, it had served its purpose, and three review rounds in a row found cases that it counted wrongly. The results are in Surprises & Discoveries. Its last run, on 2026-12-23 with four Claude and three Codex sessions, had no wrong answer. Whoever measures again, for example for a new Claude Code version, should check in each session that the agent did what the test asked, and count only sessions that were asked. Date/Author: 2026-12-23, owner.


## Outcomes & Retrospective


Idle top-level sessions are parked by default after 50 minutes. The agent is asked first, and it keeps its session by naming what it waits for. An instance with six Claude sessions went from 57 processes and 1,658 MiB to 21 processes and 596 MiB when its four finished sessions were parked. The other two rightly kept running: one waited for something, in the other a detached job ran. A parked session answers a prompt after 4 to 9 seconds. After a reboot or an upgrade, sessions that were idle for longer than the limit come back parked and no agent is started for them.

What it does not cover:

- A timer that exists only inside the agent program is lost when the agent does not name it (issue #2222). Claude named it in every measured session.
- On Windows the first upgrade starts idle Claude sessions instead of parking them (issue #2259).
- A dashboard from before the change that is still open closes the pane of a session that parks. Restarting the dashboard cures that.
- A dead worker's session is started, not parked, when the worker wrote events that the daemon had not read. This costs one agent start and loses nothing.
- Only Claude and Codex were measured. Mjolnir does not ask agents that cannot answer without a person's approval, so their sessions keep running until a reboot or an upgrade.

What to do differently: the checks with real agents found what the unit tests could not. A unit test had built by hand a record that the program never writes, and the rule it proved refused every real session. The question to the agent also replaced most of the guessing that made the first attempt fail review: the worker's own checks only have to be cautious, not complete.


## Context and Orientation


Sub-agent parking is the pattern to extend. `ParkSubagentWorker` in `go/internal/controller/controller_subagent_park.go` takes the worker's idle reservation through `controller_checkpoint_workspace_lease.go`, stops the worker with `StopWorkerAfterTargetRecovery`, saves the login and the native session ID, and records Parked. `UnparkSubagentWorker` in the same file starts it again; `BeginSubagentUnpark` in `go/internal/store/database_worker_restart.go` moves the record from Parked to Running and writes a restart intent in one transaction. The daemon serializes both with every other lifecycle operation in `go/internal/daemon/daemon_subagent_park.go`.

The worker answers `ReserveIdle` in `go/internal/worker/relay_requests.go`. Its verdict is `core.IdleFor` in `go/internal/core/activity.go`. `scanProcesses` in `go/internal/worker/work_facts.go` lists the processes that belong to a session and are not the harness's own; its Windows reader returns an error today.

A top-level session appears live to the dashboard through `RuntimeProjection.Sessions`, which holds the worker's last snapshot. When the actor that talks to a worker is retired, `installRelaySessions` in `go/internal/daemon/daemon_owner.go` drops that snapshot and the transcript tail.

Three research reports with file and line references are in this session's report directories (`recon-parked-alerts`, `recon-idle-reservation`, `recon-wake-paths`). They are working notes and are not checked in; what matters from them is written here.


## Plan of Work


### Milestone 1: scheduled wakeups count as work


A wakeup or cron job set through Mjolnir's own tools is a timer in the worker process. The worker now counts them on the relay writer, beside the open session terminals, and refuses `ReserveIdle` with `Unrequested` set while one is pending. Nothing can be scheduled under a held barrier. This also fixes automatic upgrades and sub-agent parking, which silently dropped such wakeups. Proof: `TestAPendingWakeupOrCronJobRefusesAnUnrequestedReplacement` in `go/internal/worker`.


### Milestone 2: the worker decides whether it may be parked


In `go/internal/core/relay.go` add `RelayIdleParkProtocol = 129` and make it the current version. In `go/internal/core/relay_protocol.go` give `RelayRequestReserveIdle` an optional `Park` member holding `MinIdleMs`, omitted from the encoding when nil, and give the reservation's answer an optional English `Refused` reason, also omitted when nil. A request with `Park` set requires protocol 129 on both sides; the client in `go/internal/sessionruntime/worker_client_relay.go` must refuse to send it to an older worker with a typed error, and must never fall back to the plain request.

In the worker, a `ReserveIdle` with `Park` is always treated as unrequested. Before the decision, off the relay writer, run the process scan with the live observer. Then, in one step on the writer, refuse if any of these holds: the shared verdict is not idle; a session terminal is open or a wakeup is scheduled; the session has been idle for less than `MinIdleMs`, measured from the later of the worker's start and `IdleSinceMs`; the scan failed, or found a running process; the harness launch or the relay's latest ordinal changed since the scan began. Otherwise submit the barrier as today. A park reservation is answered once: a request that repeats a handled command ID is refused. Port the Windows process reader from the old branch's `go/internal/worker/work_facts_windows.go` so that Windows sessions are covered by the same rule.

Tests, in `go/internal/worker`: a live detached process refuses and its exit allows; an unreadable table refuses; a turn or process that begins between the scan and the decision refuses; a worker that just started refuses although `IdleSinceMs` is old; an older worker is never asked. One wire test for the new optional members against the protocol 128 shape.


### Milestone 3: the store treats a parked session by its role


Generalize `BeginSubagentUnpark` and its failure path to any session, keeping child-only effects for children (the branch's `BeginSessionUnpark` and `FailSessionUnparkWithRollback` fit). Record a parked top-level session in one transaction together with its native session ID.

Give messages the right `unpark` flag at the place that writes them. A message that calls for a turn starts a parked top-level session; a passive one waits. Answers and follow-up questions on a Decision Card, review verdicts, sub-agent failures, GitHub alerts, returned messages and peer messages unpark. A sub-agent's finished report and an oracle pool result use the `wake` value they already compute, because a quiet result must stay quiet. The operator-away summary keeps `unpark = false`. Messages queued by an older daemon with `wake` set and `unpark` clear must not strand: the daemon does not park a session that has an undelivered waking message, whatever its `unpark` flag.

Keep polling GitHub for parked top-level subscribers. In the removed-host path (`markSessionTargetMissingWith` and its daemon caller) and in EC2 host replacement, decide by whether the session is a sub-agent, not by whether it is parked: a top-level session follows the ordinary rule for a session whose host is gone, with its visible notice. A direct Destroy of a parked session without its own environment stays limited to sub-agents.

Tests, in `go/internal/store` and `go/internal/core`: the transaction boundaries, quiet and waking producers, and host loss for a parked top-level session, which fails on master.


### Milestone 4: parking and waking in the daemon


Add `[advanced].idle_park_after_minutes`, an optional whole number: absent means the default, zero means off. In this milestone the default is off.

Park: under the session's lifecycle admission check that it is a running top-level session that owns its environment, holds no failure, has no close requested, no input being routed, no startup prompt and no undelivered waking message, and no sub-agent of its own with a live worker in the same environment. Reserve with the park terms. While the barrier is held, wait until the Activity feed and the Work Complete tracker have stored everything the worker published, using the existing writer; if that fails, release and try later. Then stop, record and retire the actor as sub-agent parking does.

Unpark: generalize `UnparkSubagentWorker`, start a stopped container first, and keep one joinable operation so that several callers wait for the same start. Add one function that every input path calls before it looks for a live worker, which counts the input as being routed until the worker or the outbox has it, so a park cannot slip in between. The callers are API prompts and messages, peer messages, events that ask for a turn, web prompts and shell commands, dashboard prompts and shell commands, queued startup prompts, opening a new terminal, starting a review, and `mj resume` with unchanged placement. Reattaching, resizing, reading and typing a draft do not wake. Move, Suspend, Destroy and workspace deletion work on a parked top-level session without waking it.

A supervised sweep looks every minute for sessions that may be parked: the agent declared itself done or left the question unanswered, or the session never had a turn and is past the limit. It looks for them from the daemon's index. A refusal is retried with a doubling delay per session, starting at five minutes and ending at the idle limit, and starts over when the session has a new turn. The sweep does no work while a daemon handoff is draining. A completed park or unpark logs one INFO line with elapsed time.

Display facts: derive a parked top-level session's list badge from its unread entries in the published Activity feed; let its Work Complete notice show; keep its transcript tail when the actor is retired and read it from SQLite on demand after a daemon restart; offer Prompt, Shell and Open but not Resume, because the web viewer takes Resume to mean suspended. Never present a worker that is not there.

Tests: a prompt that arrives while a park is under way is delivered exactly once; two callers join one unpark; an unpark that fails returns the session to Parked and keeps the message; an unread alert and its badge survive park, daemon restart and wake, and a dismissed or read one does not return; a parked session is not polled or relaunched after a restart; Suspend, Move and Destroy of a parked top-level session.


### Milestone 4b: ask the agent


The worker-hosted `mj-util` tool server gets a tool `park`, offered by every agent program whether or not GitHub events are on. It takes one optional argument, `waiting_for`: left out, the agent declares itself done; given, it says what the agent waits for and the session stays running. The question says plainly that the session is parked unless the agent answers with `waiting_for`. The description says to call it only when Mjolnir asks or the user tells it to, so that agents do not call it after every answer. A call outside a turn is refused.

One optional member of the relay snapshot, `ParkInquiry`, owns the facts: the ordinal of the latest real turn, whether the question was asked after it, how its turn ended, and the agent's answer. It changes only on the relay writer. A real turn, including one the agent program starts by itself, resets it; the question's own turn never does. The session may be parked when the agent declared itself done, or when the question's turn ended normally without `waiting_for`. A `waiting_for` answer restarts the idle clock, after which the session is asked again. A question whose turn failed or was cancelled, or that was not finished when the worker stopped, counts as not asked. Accepting the question and marking it asked is one commit. The idle time is the condition for asking, not for parking, because the question's own turn restarts it. The park reservation checks the inquiry in the same step as everything else.

The question is a relay command of its own, modelled on `RelayCommandHandbackReminder`, with its own producer in the generated command ID, so that every reader derives "this is the park question" from the ID it already has. The worker refuses it unless the session could be parked now but for the missing declaration. The daemon sends it when the sweep finds a session past the limit that has not been asked, and not while the login's quota is known to be used up. A declaration made because the user asked for it is honoured by the next sweep even when `idle_park_after_minutes` is 0.

The question's turn is visible but quiet. The transcript shows the question as a system line and what the agent did as usual. These five things differ from an ordinary turn, each at the one place that owns it:

1. When the turn completes, no assessment, message rating or retry runs, the last reply does not change, and a failure is logged and dropped. The exception is a turn that used any tool besides `park`: it did work, so it is assessed like any other and may alert.
2. Work Complete and the dashboard's busy display use a view of the worker's facts without the question. Physical checks (dispatch, reservation, checkpoint, upgrade) keep the truth.
3. Projecting events of the question's turn does not move the session's activity time, so its place in the list stays.
4. The lists need no exception for the preview. A parked session shows "Parked" in the web viewer and the desktop app.
5. Input that arrives meanwhile is queued and starts the next turn. It is not steered into the question, and the question takes no mail or other context with it.

Where the tool cannot be offered or would need a person's approval (an older Muse without tool servers, a plan mode that prompts), Mjolnir does not ask and the session stays running.

Before Milestone 5 turns the default on, measure the answers: for each agent program, run sessions that are finished and sessions that wait on a native timer, a background job, a sub-agent or the user, and count the wrong answers in each direction. A wrong "done" while something is pending is the one that matters.


### Milestone 5: show it and turn it on


The dashboard keeps a parked session's pane open, shows its stored transcript, accepts a draft, and sends a prompt or a `!` command through the waking path. The web viewer's conversation header says Parked and its composer says that sending wakes the session. Add the setting to Settings with its help text, translate all new text into every catalog, document it in `go/internal/core/assets/skills/mj/references/configuration.md` and the public docs, rebuild the embedded web bundle, and set the default to 50.


### Milestone 6: do not start what would be parked


Once sessions are parked, a reboot or a dormant instance starts nothing for them. What remains is the backlog from before: sessions recorded as Running that have been idle for days when this version is installed, when the host reboots, or when an old instance such as `s58-judge` is started. Without this step the daemon starts or replaces the worker of each, then asks each of them, with a cold prompt cache, a limit later.

The first part of the rule is one function in the daemon, on stored facts: the limit is on; the session is top-level, Running and owns its environment; its last turn ended as completed, longer ago than the limit (`last_turn_outcome_json.completed_at_ms`; never `last_activity_at_ms`); the stored projection shows no turn, queued prompt or open question; and the stored refusals of an ordinary park (`idleParkRefusal`: a failure, a live borrower, a startup prompt, a waking message) do not apply. For a dead worker the daemon must also have decided whether that turn completed the work (`session_work_complete`), and no restart of the worker may be unfinished. A missing fact means "start it as today". So does a Claude session whose launch directory holds `.claude/scheduled_tasks.json`, or for which that cannot be checked.

Two places ask it, and both then run the same housekeeping park operation as the sweep, which checks the rule again under its own admission:

1. Dead worker: in `session_manager_recovery.go`, after the worker is proven dead, no launch is pending and before a restart intent is written. Recovery hands the session to the daemon, releases its own admission first, and does nothing else in that pass. There is no worker to reserve or stop, so the park only records the session as Parked. If the park is refused, the next pass recovers the worker as today.
2. Automatic upgrade: in the upgrade supervisor, for a worker it has established it would replace. The park takes the reservation the upgrade would have taken, not the one with park terms, because workers from before protocol 129 cannot answer that one, and it ends exactly what the upgrade would have ended.

A dead worker's journal is read before its session is parked (`mj-worker worker inspect-root --mode summary`), under the park's own admission. The session is started as today when the journal cannot be read, does not end with the last event the daemon stored (same ordinal and digest), holds an unread notice that is not in the Activity feed, shows less idle time than the limit, or refuses a park without a question. It is also started when a message that calls for a turn was accepted and has not had one (`store.SessionHasTurnToCome`). A daemon that stops between storing a turn and announcing it therefore costs one agent start, never an unseen reply.

Tests: a dead worker's session past the limit comes back parked, wakes with its native session, and its unread alert is still there; one with a newer unfinished turn, a queued prompt or the limit off is started; an old-protocol worker due for an upgrade is parked and not replaced; input held during recovery wins.


### Milestone 7: prove it end to end


In an isolated instance, with real binaries and at least a Claude and a Codex session: park, browse without waking, wake by prompt, by message and by terminal; a `nohup sleep` keeps a session unparked; restart the daemon while parked; kill all workers and the daemon to imitate a reboot and confirm that sessions past the limit come back parked. Record process counts and memory before and after.


## Concrete Steps


Work in the repository root. Focused tests run with `go/scripts/go-dev test ./internal/<package> -run <filter> -count=1`. Check formatting with `gofmt -l go/internal`, vet with `go/scripts/go-dev vet`, and also `GOOS=darwin go vet` and `GOOS=windows go vet` from `go/` for each changed package. Build runnable binaries with `go/scripts/build.sh` and use them only with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance idlepark ...`. Each milestone is committed, reviewed and pushed by itself.


## Validation and Acceptance


The feature is accepted when the walk-through in Purpose works in the dashboard and the web viewer, a session with a running background process or a scheduled wakeup stays running, no message or prompt is lost or delivered twice across a park, and the end-to-end run of Milestone 7 passes. With the setting at 0 no session is ever parked, and sessions that are already parked still wake.


## Idempotence and Recovery


Parking changes no files of the session. If it fails before the record is saved, the session is still Running and ordinary recovery starts its worker again. If waking fails, the record returns to Parked and the input stays queued or is returned to the draft. Setting `idle_park_after_minutes = 0` stops further parking at once.


## Interfaces and Dependencies


At the end of Milestone 2 `core.RelayRequestReserveIdle` has `Park *IdleParkTerms` with `MinIdleMs uint64`, and `core.RelayResponsePayloadIdleReservation` has `Refused *string`. At the end of Milestone 3 `store.BeginSessionUnpark` and `store.FailSessionUnparkWithRollback` accept any parked session. At the end of Milestone 4 the controller has `ParkIdleSession` and `UnparkSession`, and the daemon has one `EnsureSessionAwakeForInput` that all input paths use. No database migration is planned; if one proves necessary, record why in the Decision Log and classify it as `go/internal/store/database_schema.go` requires.
