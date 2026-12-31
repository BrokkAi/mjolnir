---
title: Session lifecycle
description: Create, queue, detach, checkpoint, stop, resume, import, and recover Mjolnir sessions.
---

A Mjolnir session is a durable conversation plus the target on which its coding harness runs. The dashboard may come and go: the target-side worker owns the durable prompt queue and event journal, while the per-user daemon owns connection, lifecycle, and checkpoint orchestration plus a local projection of that state.

## Session status symbols

Each terminal session row starts with a fixed status symbol. Symbols stay visible in collapsed projects, minimized session lists, narrow sidebars, and workspace previews.

| Symbol | Status |
| --- | --- |
| `◐` | Working, including reviews and background commands |
| `?` | Open decision, permission request or input form |
| `!` | Important update, including a possible question in a reply |
| `✓` | Idle with unread activity, or a completed clean review |
| `○` | Idle with no unread activity, including a parked session or sub-agent (its row reads "Parked") |
| `·` | Activity not yet available |
| `×` | Disconnected or unreachable |
| `×` | Failed or lost |
| `↑` | Starting |
| `↻` | Resuming |
| `⇄` | Moving |
| `▣` | Checkpointing |
| `↓` | Suspending, or a sub-agent stopping because its parent is suspending |
| `■` | Suspended |
| `⊗` | Destroying |

A failure takes precedence over an unreachable worker, which takes precedence over a request for input, which takes precedence over unread activity. Reading a completed session changes its check mark to the idle circle.

With the ASCII symbol set (**Settings → Advanced → Symbols**, or automatically on
a terminal without UTF-8) the same states read `*` working, `?` waiting, `!` important, `+`
unread, `-` idle, `.` unknown, `x` unreachable, `x` failed, `^` starting, `~`
resuming, `<>` moving, `#` checkpointing, `v` suspending, `=` suspended, and `X`
destroying.

For notification controls and delivery, see [Notifications](/notifications/).

## Needs attention

A session needs attention when it is waiting for you rather than working. There are five reasons, from most to least urgent:

1. `×` **Failed**: the session, its last stop or move, or its review failed.
2. `×` **Unreachable**: the worker cannot be reached, so nothing shown about the session is current.
3. `?` **Needs input** means you have an explicit request to answer in Decisions.
4. `!` **Important** clears when you view Activity.
5. `✓` **Unread**: the turn finished and nobody has read what it said.

A session that is working, starting, suspending, or already read needs no attention.

Each workspace tab carries the most urgent symbol among its own sessions and how many of them are flagged, as in `Default !2`. A tab with nothing flagged carries no badge. A folded project heading and a minimized Sessions pane carry the same badge.

`prefix+o` opens the next session that needs you, in that order, and switches workspace when the next one is on another tab. `prefix+a` marks every session read, which clears only the `✓` reason; questions, failures, and unreachable sessions stay flagged. See [Sessions that need you](/terminal-surface/#sessions-that-need-you).

A stopped session whose failure needs you stays in Sessions until you resume it, dismiss the failure, or destroy it. `prefix+o` selects its row. Enter resumes it, and `.` opens its actions, which include **Dismiss failure** and **Destroy session**.

## Create a session

Press **Create**, `n`, `N`, or `prefix+c` anywhere in the terminal
dashboard. The full wizard resolves four things:

1. A [profile](/profiles/) selects Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH, Antigravity, MiniMax Code, Copilot CLI, or Mistral Vibe and the credentials to use.
2. A [target](/targets/) selects the local, container, SSH, or EC2 environment.
3. A project source supplies the working directory: a [bundle](/workspaces-bundles/) for a managed target, or an existing directory for a bare target. A local bare directory need not be a Git checkout; an SSH bare directory does.
4. A final launch review, with optional attached directories and per-session container sizing where the target supports them.

When only one target is available and it has no size to set, the wizard
chooses that target and skips the target step. For example, on a host without
Podman or Docker, `localhost` is the only target. The step numbers then count
three steps, and the review still shows the target. A container or EC2 target
keeps its step even when it is the only one, because you set its size there.

**Create isolated checkout** on the final review controls whether a bare Git
session gets a separate checkout or uses the selected directory directly. It
defaults on for primary checkouts and off for linked worktrees. Containers, VMs,
and plain directories leave it disabled. The terminal and web reviews both
offer this choice. Opening an empty workspace does not create a session.

Provisioning runs in the background. The new row appears immediately in Sessions, its status changes as each launch stage completes, and a failure remains visible with useful diagnostics. `prefix+shift+c` cancels an in-flight launch without blocking the rest of the dashboard.

Mjolnir saves each session's CPU, memory, and attached directories in its state database. To edit them, open the command palette (`prefix+:`) and choose **Container settings**. Enter whole CPUs and memory in GiB.

If you change only the size, Mjolnir can update the session's own Podman or Docker container without waking a parked worker. Clearing an override restores the target's default size. Removing limits entirely or changing attached directories may require you to confirm a replacement. If the session has no container, the settings apply on its next creation. Host capacity counts the applied size.

## Work, queue, and cancel

Type in Prompt and press `Enter`. If the harness is already answering, another submitted prompt joins that session's durable queue. The queue continues in order even after every terminal and browser client disconnects.

The prompt surface also understands:

- `!command` to run `bash -lc` independently inside the session workspace.
- `/config` to open a settings dialog listing user-settable settings the
  active harness advertises. The target permission policy owns permission
  settings; use `/plan` and `/implement` to enter or leave Plan. `/config <key>` opens that setting's values, while
  `/config <key> <value>` applies one directly. A change submitted during a
  turn queues with the other work.
- `/model` and `/effort` to change the harness settings. A change submitted during a turn queues with the other work.
- `/fast`, `/plan`, and `/implement` when the active harness exposes the corresponding mode.
- `/review` for a push review of committed work; see [Code review](/turn-review/).
- Agent-advertised slash commands, which appear in completion beside Mjolnir's local commands.

Press `Esc` to cancel the active agent turn or shell command. This does not stop the worker, delete queued prompts, or detach the client. A prompt still waiting to join the running turn stays queued and runs next, so `Esc` is also how you stop waiting for a long tool call. Use `prefix+shift+c` only for a lifecycle operation such as launch, resume, or stop.

### When a turn goes quiet

A turn normally ends when the harness answers. If the harness bridge process exits, its connection closes, or the worker restarts, Mjolnir reports a failed turn within seconds, with the reason in `mj wait` and in the transcript. Optional stall bounds and key-enabled turn classification can also end Mjolnir’s tracked turn, as described below.

Silence is different. A turn can send nothing at all for a long time and be perfectly healthy, because a twenty-minute build produces no protocol traffic. Unless the turn classifier confidently identifies a request for your input, Mjolnir reports the silence and leaves the decision to you. Once a running turn has been quiet for a minute, `mj sessions --session <id>` prints `running, no harness activity for about N minutes`, `mj wait` says the same in its timeout message, and the session row in the terminal and web surfaces shows a `Quiet` clock beside the turn and step clocks. If you decide the turn is not coming back, end it with `mj interrupt-turn` or `Esc`.

For a running Codex goal, `Esc` and `mj interrupt-turn --session <id>` interrupt the current turn. Pause the goal to prevent another turn from starting. Between turns there is nothing to interrupt.

If Mjolnir reports that the turn changed, check what’s running and interrupt again if needed. If the message tells you to wait for the previous prompt, Codex has already started another turn. Interrupt again once that prompt finishes. Codex receives the interrupt for the session, so a new turn that starts during delivery can receive it. An approval already sent can still take effect.

An adapter can occasionally write its final message and commit, then fail to send the reply that closes the turn. After a long silence, when nothing is still running and the last reply reads like a handback, the Jev classifier (see below) can end the tracked turn. The harness connection stays open, so a late reply may still appear in the transcript. The `MJ_TURN_STALL_TIMEOUT_MS` option fails a turn with reason `harness_inactive` after the configured silence. It is off by default because it also ends healthy turns that are merely slow.

Mjolnir asks **Jev**, a hosted classifier, to read a few things that are hard to know from the harness alone: whether the agent is waiting for you, whether it is stopping, whether it asked the same question again while you are AFK, and whether a background process still matters. Jev is Fastino's GLiDE classifier, reached through a Brokk-run proxy, and it needs no key from you; you can [use your own provider](/configuration/#your-own-provider) instead, such as OpenAI's Decisions API or a Clef model (experimental). It receives recent conversation text, so it can be switched off: clear **Settings → Privacy → Jev classifier**, or set `enabled = false` under `[jev]` in `config.toml`. See [What leaves this machine](/security/#what-leaves-this-machine-by-default).

When Jev is confident that a running turn is waiting for you, the session is marked as waiting (`mj wait` returns `input_required`) even though the harness may still be running. When a finished reply leaves background tasks listed, Jev decides whether the agent is idle or expecting to continue. Low confidence, rate limits and failed requests change nothing: the session keeps its ordinary status, and failed requests are retried after a minute, backing off to five.

Jev also helps decide when a session is quiet, meaning its worker can be replaced by an upgrade, checkpointed, or moved without losing anything. A turn, a tool call, a queued message, or an active goal always keeps a session busy. When the only thing left is a background command, such as an idle watcher or a server left up for later, a confident "nobody needs this" lets the session count as quiet, and the command stops with the worker. From worker protocol 136, an automatic upgrade also waits for any other process the agent started that the worker can see. Without a confident answer, any leftover background work keeps the session busy. Your own shells are never judged this way.

Each Jev request is also recorded in `jev-decisions/` under the daemon data directory and each worker root (four rotating 8 MiB files per owner) so you can see what was sent and what Mjolnir did with the answer. These files contain conversation text, and old entries expire through rotation. When Jev identifies a running turn as waiting for input, the transcript shows: **Classifier: The agent appears to be waiting for you. The harness may still be running.** When it ends a stale turn, the notice says the agent appeared to be wrapping up and that the harness may still be running.

## How Mjolnir sub-agents work

With Mjolnir delegation enabled, a parent uses `mj-agents` `spawn_worker` to
start a child. When both task types are configured, `straightforward` is for
bounded work with a clear path and `subtle` for work needing more judgment;
with only Straightforward configured the tool has no task-type argument.
`spawn_worker` returns a child ID and `report_dir`; `list_agents` shows status,
including startup failures. A child ends its assignment with a handback report;
longer evidence belongs in its report directory. Use `fetch` to list or copy
files and directories from a child's target, and `close` when the child is no
longer needed.

`send_message` can deliver to a busy recipient at the next tool boundary on
supported harnesses; otherwise it queues a turn. It wakes idle recipients and
restarts parked children. Codex using the DeepSeek API receives messages after
the current turn. Claude Code, Codex, DSH, OpenCode, and Antigravity support
Mjolnir delegation tools; the available tools depend on the session's role and
configuration. See [Profiles](/profiles/) for setup.

## Session actions

The **⋯** button on a session row, `.` on the Sessions pane, and `prefix+.`
open the session's action menu. The menu groups its actions under dividers:

- **Content**: **Changed files** lists the files the session's checkout has
  changed, with the branch and its distance from upstream.
- **Organize**: **Rename…**, **Pin…**, and **Unpin**.
- **Lifecycle**: **Container settings** (container sessions only), **Move…**,
  **Suspend…**, and **Restart**.
- After a plain divider: **Destroy…**.

A **Copy session ID** button sits in the menu's top right corner.

The menu leaves out an action that does not apply to the session. An action
that applies but cannot run yet stays in the menu, greyed, with the reason.

**Copy session ID** puts the session's full ID on the clipboard, for commands
such as `mj wait --session <id>`. The footer confirms the copy with the ID's
first eight characters.

Right-clicking a session row in the terminal opens a small menu at the pointer,
for that row's session and without moving the selection:

- **Dismiss failure** appears only for a failure you can dismiss.
- **Copy session ID**, the same copy as above.
- **New session with these settings** starts a new top-level session at once,
  with no dialog, using the session's profile, runtime, workspace, project,
  attached directories, delegation and oracle model override, review setting, GitHub
  and project-memory opt-outs, and container size. It leaves behind the
  title, conversation, parent link, and any managed worktree, for which it
  asks for a new one. A model or effort picked inside the session is not
  copied; the profile supplies them. If the profile or workspace can no longer
  be used, the new session takes another one and the footer says so. If the
  runtime or project can no longer be used, the new-session wizard opens
  instead.

## Detach and reattach

`prefix+q` detaches the current terminal client. Active turns, shell commands, and queued prompts keep running under the daemon.

Run `mj` again to reattach. Mjolnir selects the workspace and opens the session whose agent spoke most recently. You can also reconnect through the authenticated [web viewer](/web-viewer/).

While the terminal says **Opening session**, `Esc` cancels that attachment,
selecting another session switches immediately, and `prefix+q` still quits.
Opening times out after 15 seconds. A failed or cancelled open stays suspended;
press `Enter` on the session in Sessions to retry. Cancelling attachment leaves
the agent running.

A session whose target failed is never opened on its own: the startup pick
skips it, and selecting it shows a **Session failed** band with the recorded
error instead of an attach that cannot finish. `Enter` on it asks whether to
read its transcript or recover it, and **Delete session** removes it. A daemon
notice about a session in another workspace starts with that workspace's
name, and the palette's **Recent messages** keeps the whole text of every
notice, wrapped, so a long failure is readable after the footer cut it off.

Draft saves run in the background. If the daemon does not confirm a save within
15 seconds, Mjolnir reports the uncertainty and allows exit. An unconfirmed
draft-save warning remains visible after the terminal closes; reconnect to
check the saved state.

Stopping the daemon is different from detaching:

```sh
mj daemon stop
```

The daemon shuts down gracefully, but detached workers keep running. Starting `mj` again reconnects the controller.

## Checkpoints

Running sessions publish live-delta checkpoints to the daemon’s local `session-mirrors/` store on worker attach, turn completion, Git ref or commit changes, an EC2 Spot interruption notice, and explicit Suspend. Work after the latest published mirror can still be lost if the target disappears. Suspend saves a verified checkpoint before releasing the environment. Checkpoints keep Git state: branches, tags, stashes, commits, staged and unstaged changes to tracked files, and linked worktrees inside the checkout. Untracked files are lost unless first added with `git add`. Git-ignored files are never kept.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) holds large scratch files, evidence, and receipts. It is excluded from Git and daemon checkpoint mirrors. Move to another machine transfers it directly; Suspend discards it after the keep-discard consent prompt.

On Spot EC2 targets, `.mj/keep` syncs to S3 by default; on non-Spot EC2 targets, opt in with `keep_s3 = true` (the EC2 target setting; Automatic enables it on Spot) or `mj ec2 create --keep-s3`. The default bucket, `mj-keep-<account-id>-<region>`, is created lazily with public access blocked, AES-256 default encryption, versioning off, and a one-day abort-incomplete-multipart rule. Override it with `keep_bucket = "s3://bucket[/prefix]"` or `--keep-bucket s3://bucket[/prefix]`; use `keep_bucket = "off"` or `--keep-bucket off` to disable sync, including on Spot.

The daemon presigns short-lived URLs with its AWS credentials and sends them over the SSH relay; no IAM instance role is required. The worker uploads changed files directly to S3 on attach, turn completion, Git ref or commit changes, and Spot interruption notices, using multipart uploads above 16 MiB; the daemon completes multipart uploads and deletes removed keys. After EC2 host loss, automatic replacement or `mj resume` onto any target downloads and SHA-256-verifies saved files before starting the worker. A failed download or verification aborts Resume before worker start, preventing an empty directory from overwriting S3. Spot loss fencing preserves the prefix; intentional Suspend, Destroy, or Move to a target without matching S3 keep deletes the session prefix and incomplete multipart uploads.

Mjolnir verifies the archive byte-for-byte against the target's SHA-256 and verifies its internal manifest and payload hashes before using it. Credentials and live GitHub tokens are not written into checkpoints.

## Suspend safely

Select a live session, press `prefix+:`, and choose **Suspend session**. Suspending a session:

1. Freezes dispatch at a safe boundary.
2. Captures and verifies a current recovery archive.
3. Stops its Mjolnir sub-agents, if it has any (see below).
4. Terminates the owning process group or remote worker.
5. Retires the session's managed clone, container, or instance only after the worker has stopped.
6. Leaves the session record and verified archive available to resume.

If checkpoint creation or verification fails, suspension refuses teardown and
reports the failure. The session and its sub-agents keep running. Retry
suspension after resolving it. When checkpointing itself cannot complete (for
example, because the target or repository is broken), choose **Suspend without
checkpoint…** (`mj suspend --without-checkpoint`). The confirmation shows the
age of the previous checkpoint that Resume will return to — or warns when no
prior checkpoint exists, so the session cannot be resumed. Stopping without a
checkpoint releases the environment on a best-effort basis and reports any
unreachable resources as warnings.

### Parked sessions

An idle session still holds a worker and a harness in memory. Mjolnir
can stop those processes when nobody has used the session for a while. The
session is then parked.

A parked session stays in the Sessions list with its place, its unread mark and
its Activity notices, and reads "Parked". Its conversation can be read, and its
files stay where they are.

| | Parked | Suspended |
| --- | --- | --- |
| Who does it | Mjolnir, for an idle session | You |
| Worker and harness | Stopped | Stopped |
| Container, instance or checkout | Kept | Released after a recovery copy is saved |
| Where it is listed | Sessions | The **Suspended** tab of **Open** |
| How it continues | Send it something | Resume it |

**What starts it again.** Mjolnir starts a parked session when you send a
prompt, run a `!` command, open a new terminal in it or start a review, and
when a message arrives that needs a turn, such as a message from another
agent, an answer to one of its questions or a GitHub event it subscribed to.
Confirming a container upgrade, or container settings that need a new container,
also starts it, because the replacement needs its worker.
The input is delivered once the harness has loaded the conversation, which can
take tens of seconds. If the start fails, the session stays parked and Mjolnir
reports why. Opening the session, reading it and typing a draft do not start it.
You can move, suspend or destroy a parked session as it is.

**The agent is asked first.** When a session has been idle for 50 minutes, or
the time you set, Mjolnir tells its agent that it is about to stop the session's
processes. The conversation shows this as a line from Mjolnir. The agent can:

- Name something it waits for, such as a timer or a background job. The session
  keeps running, and the agent is asked again after the same idle time.
- Answer nothing, or say that nothing is pending. The session is parked soon
  afterwards.

If the question fails, for example because the provider reports an error, the
session keeps running and the agent is asked again later. A session that never
had a turn is parked without a question.

**Sessions that were idle for longer.** After a restart of the computer, or when
Mjolnir would replace a worker to upgrade it, it does not start a worker only to
ask. The session is parked at once if it was idle for longer than the time
above, its last turn ended normally, its agent did not say that it waits for
something, and nothing in the list below is pending. A Claude session with saved
scheduled tasks is started instead.

**What keeps a session running.** Mjolnir does not park a session while:

- a turn, a queued prompt, a `!` command or a review is running or waiting;
- a program the agent started is still running, even in the background;
- a terminal is open in the session;
- a wakeup or cron job set through Mjolnir's own tools is scheduled;
- a question or a permission request waits for your answer;
- a sub-agent still runs in its environment;
- it holds a failure that you have not dealt with.

**Which sessions are never asked.** Mjolnir asks only when the agent can answer
without a person's approval. The sessions below are therefore not parked just
for being idle. A restart of the computer or an upgrade can still park them, as
described above:

- any session whose agent is in plan mode;
- sessions that ask for approvals and run OpenCode, Grok Build, Copilot CLI,
  Mistral Vibe, MiniMax Code or the native Muse program, and Kimi Code sessions
  in which Mjolnir's approval rules are not installed;
- sessions whose harness does not offer Mjolnir's tools.

Sub-agents are not asked either. They are parked when their turn ends, as
described [below](#parked-sub-agents).

**Parking a session yourself.** Tell the agent to park its session. Mjolnir
parks it as soon as nothing in the list above keeps it running, also when
automatic parking is off.

**Limit.** Mjolnir cannot see a timer that exists only inside the
harness, such as one set with the harness's own scheduling tool. If the agent
does not mention it when asked, the session is parked and that timer is lost.

Set the idle time under **Settings → Advanced → Park sessions after
(minutes)**, or with `idle_park_after_minutes` in the
[`[advanced]` section](/configuration/#advanced-display-options-advanced).
The default is 50. `0` turns automatic parking off. Sessions that are already
parked still start again when you send them something.

### Parked sub-agents

A sub-agent runs on its parent's target. In a container, every live
sub-agent holds hundreds of processes and threads against the container's
process limit, even when it is only waiting. So when a sub-agent's turn ends
and its parent has been told, Mjolnir parks it:

- Its worker and harness stop, so it holds no harness processes. Parking stops
  the harness and the background commands it tracks. From protocol 136 the
  worker checks for other processes the agent started as it reserves the
  session for parking, and waits for any such process, including one started
  detached with `setsid`, to exit. With an older worker the daemon can only
  check the last reported count of live processes. So when a sub-agent's turn
  ends, its worker observes which processes it can find in the worker's
  process tree or carrying this session's marker, and what the working tree
  holds, before it
  publishes the turn's outcome. The two are read together, and the facts are
  part of the outcome record, so the report the parent receives lists them as
  Mjolnir's observation, ahead of the child's own text, and nothing waits for
  them afterwards. A process outside that scope, such as a job started with
  `env -i setsid` whose launching shell has exited, is not seen. There is no
  time limit on the observation: the sub-agent's next turn starts after it. It
  ends early only if the harness stops or exits, and the outcome then says the
  facts are unavailable and why. A turn recorded by an older worker has no
  facts, and the report says so. `list_agents` shows the same lines under
  `facts`.
- Its conversation, its report, and the files on its target stay. Its row
  shows the idle symbol and reads "Parked". The report message the parent
  receives and `list_agents` show it as finished, with `"parked": true`.
- Mjolnir parks a sub-agent only when nothing is queued for it. A sub-agent
  that Mjolnir reminded to hand back its report is parked after the reminder
  turn ends.
- When the parent sends it a message with `send_message`, Mjolnir starts it again in
  place, waits until its harness has loaded its conversation, and then
  delivers the input. That can take tens of seconds. If the start fails, the
  sub-agent stays parked, and the parent is told what failed so it can try
  again.
- If parking fails, the sub-agent stays live and the failure is logged.

A session may have at most `max_concurrent` live sub-agents (see
[Sub-agents configuration](/configuration/#sub-agents-subagents)). A
sub-agent counts while it holds processes, idle or not; a parked, stopped, or
failed sub-agent does not. A `spawn`, or a `send_message` that would start a
parked sub-agent, is refused over the limit. The refusal lists the live
sub-agents with their state and says that a sub-agent frees its slot when it
hands back or is closed.

When a sub-agent cannot start because its container ran out of process slots,
the parent is told that plainly, with the container's `pids.current` and
`pids.max` when Mjolnir can read them, and is asked to close sub-agents it no
longer needs.

Closing a parked sub-agent does not start it: it ends the same way as closing
an idle one, and `list_agents` then reports it as `"stopped"`.

### Sub-agents and suspend

A session that uses Mjolnir's sub-agents gets each child's work back as the
report the child hands back. Suspending the session suspends only the session
itself:

- Each active sub-agent is stopped and removed, without a recovery copy of its
  own. Its conversation is added to the history index first, so
  `mj sessions --session <child-id>` still finds it.
- While a sub-agent stops, its row and its conversation say "Stopping".
- A sub-agent that already handed back its report, or that is parked, is
  stopped without a warning, since its report already reached the session. A
  parked sub-agent is not started first.
- When a sub-agent has not handed back yet, Mjolnir says so: "2 sub-agents
  have not handed back; suspending stops them". The terminal and the web
  viewer ask for confirmation first when they can see a sub-agent still at
  work; the terminal names up to three of them, then counts the rest
  ("Sub-agents "Alpha", "Bravo", "Charlie" and 2 more have not handed
  back"). `mj suspend` prints the warning when the suspend is accepted, and
  the API returns it in its answer.
- The sub-agents stop only after the session's recovery copy is verified, so
  a suspend that fails before that point leaves them running.
- A sub-agent that cannot be stopped normally, for example because its target
  cannot be reached, is removed anyway. It never makes the session's suspend
  fail.

When the session resumes, one line in its conversation lists the sub-agents
the suspend stopped, and its agent is told on its first prompt: which
sub-agents were stopped, what each was working on, whether each had handed
back, and that the work not handed back was lost. The agent can start them
again with `spawn` if it still needs that work. The agent is told once; if the
session is suspended again before its next prompt, it is not told again. If a
suspend or a discard fails after it stopped sub-agents and the session is
still running, the session is told at once in the same way, without waiting
for a resume.

**Destroy session…** is a separate irreversible action in both terminal and web
interfaces. It removes the environment, managed checkout, and recovery archive,
so work that was not pushed or exported is lost. The conversation is archived,
not deleted: `mj sessions --session <id>` then lists the session as `archived`,
and `mj resume --history <id>` starts a new session from its conversation (see
[Session history](#session-history)).
New managed clones have no branch
in the source repository; their branches survive only in a published remote or
the recovery archive. Older linked worktrees keep their managed branch by default
and offer a choice to delete it.

**Interrupt turn** leaves the environment available for further prompts.
On Codex sessions, interrupting a turn stops the agent, but a shell command the
turn was running can keep running until it exits on its own. Codex does not list
that command as a background task, so `mj stop-task` cannot stop it either
([openai/codex#42717](https://github.com/openai/codex/issues/42717)).
**Close pane** only dismisses a viewer; it does not interrupt or suspend a session.

## Resume on a fresh target

`prefix+g` and the **Open** button open the session dialog on the running
sessions. Press `→` once for the **Suspended** tab, which lists every non-live
Mjolnir session, including records that were previously archived by a provider.
Provider archive metadata is shown read-only. Pressing Enter on a row opens the
resume wizard, which lets you:

- keep the original profile or choose another harness profile;
- choose a compatible target and adjust its resources (when only one target
  suits the session and it has no size to set, the wizard chooses it and
  skips that step);
- review or update repository origins if the archived Git history no longer exists at the configured source;
- keep the pending prompt queue or discard it before launch.

Resume provisions a fresh target and restores the verified archive; it does not revive a stale container or instance in place. The wizard checks target compatibility before provisioning.

A resumed container session runs on the image the destination target would give a new session of its project today: the project's image for that platform when one is assigned, otherwise the target's `image`, otherwise the default session image. It does not keep the image it was created with, even on the same target. Tools a project needs come from its [recipe](/project-environments/), which runs again on whatever image the session lands on; anything installed by hand inside the old container is not carried over.

Cross-harness resume is supported. When the new profile uses a different harness, Mjolnir condenses the canonical transcript into a size-bounded handoff. The repository state and visible conversation survive, but harness-private implementation details do not become portable history.

### Resume from a script

```text
mj resume --session <id> [--profile <id>] [--target <id>] [--queue start|discard]
mj wait --session <id>
```

`mj resume` runs the same operation as the wizard, without one. The session's
own record supplies the profile and target when the command names none, so
closing a session after capture and continuing it later is scriptable:
`mj suspend --session <id>`, then `mj resume --session <id>` when you want it
back. The command answers as soon as the daemon has taken the session; `mj wait`
blocks while the resume runs and reports the reason if it fails. Afterwards
`mj set-config`, `mj prompt` and `mj message` work as they do for any live session. The same
operation is `POST /api/v1/sessions/{id}/resume` in the
[HTTP API](/api-reference/#resume-a-suspended-session).

To test native recovery for one selected session, use **Restart agent** in
the terminal command palette, or suspend and resume that session with the
commands above. This stops its worker and starts a new one, which attempts to
reload the recorded native session. For container sessions, **Restart agent**
always keeps the current container and
its filesystem, including workspace files, caches and manually installed tools.
Changed image defaults, attachments or sizing never turn Restart into container
replacement. Saved attachments and sizing apply when a new environment is
explicitly created.

Choose **Upgrade container and restart…** from the session menu or the alternative
in the Restart dialog to select a newer image. The confirmation shows both images
and explains that workspace and cache mounts are reattached while writable-layer
state, such as manually installed packages, may be lost. A checkpoint does not
preserve the whole environment. A busy worker finishes accepted work before the
upgrade starts. Pending upgrades survive daemon replacement and may be cancelled
before replacement begins. Unsupported storage layouts fail before stopping the
worker. See [Containers](/containers/) for the preservation boundary.

Restarting only the Mjolnir daemon leaves
detached workers running and does not exercise native reload. If Codex or
Claude reports that a never-prompted native session is missing, Mjolnir warns
and opens a new empty native session under the same Mjolnir session ID. A
native session with recorded use is not replaced this way. For worker
attribution during diagnosis, workers launched by current Mjolnir versions
carry their owning `MJ_INSTANCE` in the process environment; workers launched
before that marker was added acquire it after a supported session restart.

### Resume a local session into a container

A session that runs the agent in a directory on this machine can resume on an
isolated target when that directory is a whole Git checkout with a network
remote. Choosing such a target shows what the move will do before anything is
stopped, and asks you to confirm it:

- which remote is cloned, which branch the session continues on, and where
  `git push` will go;
- how many commits are not on the remote yet, because those travel inside the
  checkpoint;
- staged and unstaged changes to tracked files, which travel with that Git state;
- that untracked files and Git-ignored files are not copied;
- whether the checkout stays behind on this machine.

What travels is the checkout's Git state: commits on no remote branch, staged
and unstaged changes to tracked files, and linked worktrees inside the
checkout. `$MJ_KEEP_DIR` travels when the session is moved to another machine;
suspend does not save it. Untracked files do not travel unless they are
`git add`ed first. They stay in your own checkout, and are lost with a managed
clone or worktree. Git-ignored files—build output, `.env` files,
`node_modules`—never travel, and anything outside the checkout stays behind. Install steps and files
elsewhere on the host are not migrated. An in-place move keeps the environment,
so those files stay on disk.

The branch rule follows the checkout. A managed clone arrives on its selected
or default branch. A session opened directly on your own checkout arrives on
whatever branch that checkout was on, and `git push` inside the container pushes
that branch. In the second case your checkout stays on this machine and stops
tracking the session: edits made in the container do not come back on their own,
so push the branch or move the session back.

A checkout with no network remote cannot become an isolated workspace. Add one
(`git remote add origin <url>`) or keep the session on a bare target; the picker
says which it is.

## Move a live session

Use **Move…** from the session action menu when a live session should continue
with another profile, target, or both. Move is one daemon-owned operation: it
prepares and checks the destination, interrupts the active turn only after you
confirm, captures a verified checkpoint, and restores the same logical session
on the destination. Like the resume wizard, the Move wizard skips its target
step when only one target suits the session and it has no size to set.
The Move review remains available even when both destination pickers are
skipped. Its Subagents, Model, and Effort fields start from the session's
recorded policy. Changing the destination profile preserves that policy;
only an explicit edit sends an override.

How much is rebuilt depends on what changes. When the target, the attached
directories, and the resource allocation all stay the same, Move replaces only
the harness, in place. Choosing another bare target on the same machine counts
as staying the same: two local bare targets, or two SSH bare targets with the
same connection, share one worker root and workspace, so the session keeps its
environment, transfers no files, shows no **Choose files** page, and only
records the new target. In place, the container or bare worker root, the
workspace, untracked files, and build caches are kept. A compatible profile
switch also keeps the installed worker and native conversation files: it
replaces profile configuration and credentials, seeds the relay's continuation
metadata, and restarts the harness. It does not upload or restore the handoff
archive back onto the same target. An older installed worker is upgraded when
necessary to read the new launch configuration. Switching to an incompatible harness or
recovering a failed swap restores the verified handoff instead. The confirmation
says so: "Only the harness and profile are
replaced; the environment and workspace are kept." When the target changes to a different machine or runtime,
Move tears the source down and rebuilds the environment from the checkpoint,
which does not migrate a running process, installed packages, container layers,
or files outside the declared workspace. That checkpoint keeps Git state only.
Untracked and Git-ignored files are not kept. `$MJ_KEEP_DIR` is copied to the
destination and is not part of a suspend checkpoint. Either way the old harness process
stops, so running process memory is lost.

A Move that rebuilds the environment stops the session's sub-agents the same
way a suspend does (see [Sub-agents and suspend](#sub-agents-and-suspend)), and
the confirmation warns when one is still at work. An in-place Move keeps them
running when the destination harness has Mjolnir's sub-agent tools. After the
swap, one line in the conversation lists the sub-agents that were kept, and
the agent is told to collect their reports again. If the destination harness
of an in-place Move does not have those tools, Move refuses while a sub-agent
is running. A source worker older than relay protocol 32 cannot keep them, so
Move stops them, and the confirmation warns about this.

A Move that rebuilds the environment copies the workspace with rsync, so the
machine running Mjolnir, the source, and the destination each need rsync.
GNU rsync and the rsync included with macOS (including openrsync) are supported.
Move checks the required transfer options on every side before it interrupts
the session.

If an in-place swap fails, or the daemon restarts while it runs, Mjolnir does
not retry in place. It releases the environment and leaves the session suspended
with its verified checkpoint, and the UI offers retry or resume with the
previous settings.

The web viewer and terminal confirmation show both source and destination. If
the profile changes harness, the destination receives the same bounded
transcript handoff used by cross-harness resume. Target choices obey the current
resume compatibility rules; unsupported host/worktree combinations fail before
the source is interrupted.

Queued prompts and configuration commands are listed during confirmation.
**Discard queued work** is the default and drops those entries.
**Run queued work** restores the entries in their original order only after the
destination is ready. Either way, work the agent had not received yet is carried
over and sent first: a prompt accepted before the agent got it, or a settings
change the agent had not answered. A retry lists it under **Always sent after
the move**. An active prompt the agent already received is interrupted and is
never replayed automatically.

Moving a local session into a container shows the same preview and warnings
that [resuming one](#resume-a-local-session-into-a-container) does: the remote
that is cloned, the branch, the unpushed commits, the staged and unstaged
changes that are copied in, the untracked files that are not, and whether the
checkout stays behind. `mj move` prints those lines
before its prompt, and with `--yes` as well.

To change only CPU or memory, keep the same target, profile, attached
directories and sub-agent settings in **Move**. The preview shows when
Mjolnir can resize the existing Podman or Docker container. Confirming that
resize keeps the current turn, sub-agents and queued work intact. A parked
session stays parked.

The viewer offers one explicit confirmation to clear inherited resource sizing
and use destination defaults. Use the terminal Move wizard when you need to
change attached directories.

If destination launch fails, the session remains suspended with its verified
checkpoint and the UI offers retry or resume with the previous settings. If
queue admission fails after the destination is ready, the live destination is
kept so accepted commands are not replayed on another target. Closing the
browser or terminal does not cancel a move; use the operation cancellation
control explicitly.

For Codex, the archive includes the primary thread and child-agent results surfaced in its canonical transcript, not child agents' private rollouts. A stopped child agent cannot receive a follow-up after resume.

## Import a native harness session

The `prefix+g` picker also has an Import view for sessions created outside
Mjolnir. Import supports Codex rollout sessions, Claude Code, Kimi Code, Grok
Build, Muse Code, OpenCode SQLite sessions, DSH dsh-acp records, and
Antigravity CLI conversations. OpenCode sessions must have migrated to SQLite;
DSH CLI store records and Antigravity IDE sessions are not importable. Muse
imports retain their native session IDs and support workspace relocation. Muse
accepts one workspace root.

The Import view and `mj import` read the home of each enabled profile. A session Mjolnir runs writes its native history into its own staged home instead, on this machine as on every other target, so it never appears in the Import view, and your harness's own resume command, such as `codex resume` or `claude --resume`, does not list it either. Find it on the **Live**, **Suspended**, or **Archived** tab. See [Native session history](/profiles/#native-session-history).

For scripting, select a specific native UUID or the latest session:

```sh
mj import codex --latest --bundle myapp --title "Investigate flaky tests"
mj import claude --session <native-uuid> --bundle myapp
mj import grok --latest --bundle myapp
mj import muse --session <native-uuid> --bundle myapp
```

Dashboard imports that will resume in a bare Git project show any uncommitted
changes and offer one option: **Create isolated checkout**. Select it to
create a clean managed clone under `.mj/clones/<session id>` on first resume.
Source changes stay in the original checkout. Clear it to resume in that
original checkout with its current files. Import itself leaves the checkout
unchanged.

Close the source harness before importing. If it changes the session during import, select it again after it stops. Unsupported native storage versions report an error rather than importing partial history.

Edited non-Git or scratch directories are omitted. A session is imported with one checkout of each repository: when the conversation changed several checkouts of one repository, such as a main checkout and a linked worktree, the import uses one of them, the one the conversation ran in when it is among them, and leaves the others out. An interactive CLI or dashboard import shows those directories and checkouts before proceeding. For non-interactive CLI use, pass `--allow-dirty` when the checkout has uncommitted changes and, when applicable, `--allow-omitted-non-git`. See the [CLI reference](/cli-reference/#import-a-native-session) for every flag.

## Session history

Mjolnir stores searchable history in this instance’s `mj.sqlite3`. It indexes
top-level sessions as messages and tool calls finish. It keeps no child
transcripts or child tool records. Usage totals include child sessions.

On upgrade, Mjolnir reads archived conversations from the old SessionWiki
`index.db` once and leaves the file untouched. Search results may be incomplete
during import. To index native sessions for search without creating managed
sessions, run `mj import --all --history-only` or choose **Index native sessions**
in the web viewer. This scans enabled profiles on the daemon host once.
Startup, searches and session stops do not trigger a native scan for indexing.

Open the session dialog with `prefix+g` to search by title, project, ID or
transcript text. From the command line, replace `SESSION` with a session ID
or unique prefix and `ACTION` with an action ID from the results.

```sh
mj history sessions --usage
mj history search "migration"
mj history read SESSION --begin=-5 --role user
mj history summary --session SESSION --group-by command --samples 2
mj history actions --failed
mj history actions --action ACTION --input --output
mj usage --project my-project --top 5
```

The summary example groups shell calls by the first command name visible in the saved preview. Both `git status` and `git commit` count as `git`. A call to `sudo git status` counts as `sudo`. If the first statement is incomplete or the executable is unclear, the summary uses the tool name.

The read example shows user prompts among the last five messages. The range includes `--begin` and excludes `--end`. Role filtering happens after slicing. Use the snapshot index `i` from a search hit or action to read its context. For example, `--begin 12 --end 13` selects message 12. Add `--json` for structured results.

For long details, repeat `--action ACTION` with just `--input` or `--output` and pass the corresponding next offset to `--offset`. The character budget applies to the whole page.

After compaction or deletion, tool records keep a short command preview
and any known exit status, duration and error excerpt. Full output may expire.
For `spawn_*` calls, `--input` returns all recorded parameters with secrets
redacted, even after the original detail expires.

Resuming a Mjolnir session preserves action IDs. When Mjolnir reindexes a
changed native transcript, run `mj history actions` again to get its new IDs.

Set the age threshold in `config.toml`. Session History in Settings estimates
how much disk space the change would reclaim.

```toml
[sessionwiki]
archive_after_days = 30
```

### The Archived tab

The dialog's last tab, **Archived**, lists sessions whose live Mjolnir copy is
gone but whose conversation the history index still has. The pane under
the list previews the selected session's conversation. The web viewer has the
same search, Archived section, preview, and Restore button.
Scroll the preview with the wheel or by clicking and dragging its scrollbar.
When the search has transcript hits, use the up and down arrows beside the hit
count to move to the previous or next hit; `N` and `n` work from the list too.

### Restore

Pressing Enter on an archived row, or **Restore** in the viewer, starts a new
session and hands it a compacted summary of the old conversation as hidden
first-prompt context — the same compaction Mjolnir uses when a session moves
between harnesses. The new session keeps the archived session's title. It opens
in the source repository of the archived session's old managed checkout unless you
name another project directory. This is a new session, not a revival: there is
no checkpoint to restore, so the workspace starts fresh and only the
conversation carries over. An archived session with no user prompt cannot be
restored.

### What archiving deletes and keeps

With `archive_after_days = N`, Mjolnir checks every hour for sessions suspended
for at least N days. Archiving deletes the session record, recovery copies and
image attachments. Mjolnir first confirms that the history index holds the
top-level conversation. Leave `archive_after_days` unset to keep every session.

A permanently closed sub-agent that shared its parent's checkout can be
archived after the same interval, even while the parent is running. Mjolnir
keeps resumable children and children with a checkpoint ZIP. If a child has
a live-sync mirror, Mjolnir verifies that it contains no repository data
before removing it. The parent keeps its checkout and must wait until all
children are gone before it can be archived.

For independent clones and managed workspaces, Mjolnir checks every repository
in every recovery copy. If any repository has uncommitted changes or stashes,
Mjolnir keeps the whole session. Each saved branch tip and `HEAD` must be in
the history of a branch on the configured push remote. A push is enough even
if the branch hasn't merged. Git tags and notes must match the remote by
name and object ID.

Only a local independent clone can be archived with a tag that differs from
the remote or is missing there. Your separate source repository must still hold
that exact tag, including any annotation. Mjolnir checks it again just before
deletion. The session's publication status remains unknown.

If the check is inconclusive, Mjolnir keeps the session and retries after
24 hours. If a recovery copy or a recorded workspace repository source changes,
Mjolnir checks again on the next pass. Older sessions with linked worktrees
keep their branch under the legacy rule.

## Recover an orphaned worker

If the controller host crashes or its state is lost, a managed container or EC2 worker may still be alive without a matching session record. Scan for those resources:

```sh
mj recover scan
mj recover scan --json
```

The scan lists only workers this Mjolnir instance created. Two instances that share a target host, such as a QA `--instance` and your default setup, never see each other's workers unless you pass `--all-instances`, which also lists workers from older builds that carry no instance stamp. Adopting or destroying such a worker needs the same flag.

Adopt a resource after checking its reported session and target IDs:

```sh
mj recover adopt --session <session-id> --target <target-id>
```

If the session has more than one container or EC2 instance on that target, `adopt` stops and lists them. Add `--resource <name>` with the name from the last column of the scan.

While an unfinished move still needs a container or instance, for example the source that a retry would restore from, the scan leaves it out with a note, and neither command acts on it.

Only older current-v1 workers without ownership markers need `--profile` and `--bundle`. To delete an orphan instead, `mj recover destroy` requires the exact session ID twice—once as `--session` and once as `--confirm`—and, for a container or EC2 instance, its name as `--resource`. Without `--resource`, it changes nothing and prints the complete command for each container or instance it could remove. Use it only after verifying the work is not recoverable. If this Mjolnir instance has no ownership record for the environment, it stops only the worker and lists what the scan identified.

After a Mjolnir upgrade, live workers are replaced at their next quiet point, when no prompt, shell command, or queued work is active. From protocol 136, the worker checks for processes the agent started, such as a server left running, as it reserves the session for an automatic upgrade. It waits for them to exit. An upgrade you request ends them. A continuously busy session keeps its original worker until it becomes quiet or is suspended.

Older workers cannot make this check atomically. For managed sub-agents the daemon relies on the last reported count of live processes. Older top-level workers report no count, so their first automatic upgrade runs without a process scan.

Continue with [durability and recovery](/durability/) for the archive guarantees, or [troubleshooting](/troubleshooting/) when a launch, checkpoint, or resume fails.

See [Usage and quota](/usage-and-quota/) for dashboard and scheduling details.

## Quota recovery

When a turn ends at a subscription limit, Mjolnir resumes the session one minute after the limit resets, by sending a fixed prompt that asks the agent to continue the work you already requested. This also applies to turns the agent started on its own, and to sessions with background work still running. If the usage limit stopped a Codex goal, Mjolnir resumes the goal instead. A goal that has used up its own token budget is never resumed automatically; resume it yourself. New input from you or interrupting the session cancels a pending recovery.

The session shows **Checking quota** while Mjolnir works out the reset time. Quota recovery relies on the Jev classifier to recognize a quota stop, so it follows the **Settings → Privacy → Jev classifier** switch: with `[jev] enabled = false` it does not run. It skips child sessions. Workers older than relay protocol 25 are not recovered automatically until they are replaced.

The `set-container-settings` API action accepts `resource_allocation`, for example
`{"kind":"container","cpus":4,"memory_bytes":8589934592}`, alongside `session_id`
and `mounts`. The old `cpus` and `memory` string fields are refused.
