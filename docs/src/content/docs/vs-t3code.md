---
title: Mjolnir vs T3 Code
description: When a T3 Code user should consider switching to Mjolnir — comparing execution targets, session portability, durability, code review, multi-repo workspaces, and terminal-first control.
---

Mjolnir and T3 Code are open-source control planes for running coding agents.
T3 Code shines as a GUI-first, server-backed desktop, web, and mobile
environment around your machines and Git worktrees. Mjolnir is terminal-first
and separates a session from the machine and harness running it. Consider
Mjolnir when per-session isolation, moving work between hosts or harnesses,
workers that outlive the controller, or enforced review has become the hard
part of your workflow.

## What T3 Code already handles well

You do not need to switch for the basics of running agents remotely or in
parallel. T3 Code already ships:

- Electron desktop, hosted and local web, and native iOS and Android apps.
- Ten named provider integrations—Claude Code, Codex, Cursor, OpenCode, Grok
  Build, Antigravity, Kiro, Pi, Muse Code, and fx—plus ACP agents. Threads can
  switch providers mid-conversation with context handoff.
- Git worktrees and branches, inline diffs, commit and pull request actions,
  and review tools for several code hosts.
- Remote environments reached through T3 Connect, SSH, LAN, or Tailscale.
- Mobile alerts for finished or failed work and requests for input or approval.
- Cross-thread search, usage and quota views, and resume-at-reset for supported
  usage limits.
- Scheduled and webhook-triggered tasks, plus CLI and MCP interfaces for
  scripts and outside agents.
- An MIT license.

Those are real strengths. T3 Code is a strong fit when a polished GUI, provider
breadth, built-in GitHub and pull request workflows, or a native phone app is
central to how you work. See the [T3 Code README](https://github.com/pingdotgg/t3code#readme)
and its [user guides](https://github.com/pingdotgg/t3code/tree/main/docs/user)
for provider-specific details.

## Why a T3 Code user switches to Mjolnir

### Choose a disposable target for each session

T3 Code runs a provider on the machine that owns its environment. Git
worktrees separate source trees, and provider permission modes or sandboxes
offer additional controls. Mjolnir adds a target choice to each session: a
local bare checkout, Podman or Docker container, Apple container, bare SSH
host, remote container, or an EC2-backed host. Containers give an agent an
isolated environment that can be removed after its verified checkpoint; the
host and your everyday checkout do not have to become the agent's workspace.

Container targets can run harnesses in full-access mode inside that boundary.
Bare targets retain their configured approval policy. Mjolnir's `mj ec2`
commands can create and manage a remote host; the host remains until you
destroy it, while session containers are disposable. T3 can run its server on
a remote machine, but it does not provide the same per-session target and
container lifecycle in its thread flow.

Start with [targets](/targets/) and [security boundaries](/security/).

### Move a session between machines, targets, and harnesses

A T3 thread belongs to the environment that owns its project. T3 can connect
multiple environments and delegate work between them, and it can switch
providers within a thread. Mjolnir makes the session itself portable: its
identity is separate from the selected target and profile. Use **Move** to
checkpoint a session, then resume it on another compatible target, account, or
harness.

The checkpoint is verified before Mjolnir tears down the source. Same-harness
moves restore the allowlisted native session state; cross-harness moves restore
the workspace and provide a bounded handoff from the conversation. Move
interrupts the active prompt and does not preserve the running process's
memory. It is a controlled way to continue the logical session elsewhere, not
a transparent migration of a live process.

See [session lifecycle](/sessions/) and [durability and recovery](/durability/).

### Keep target-side workers running through controller restarts

T3 Code's server owns provider processes. Closing a browser or mobile client
does not stop a server-hosted turn, but closing the last desktop window stops
its local server on Linux and Windows (on macOS the desktop app keeps running
until quit), and quitting the desktop app or restarting the T3 service
interrupts active turns.

Mjolnir separates the controller daemon from a worker that runs beside each
session's harness. Detaching the terminal or browser leaves the worker and
its durable prompt queue running. Restarting or upgrading the daemon does not
stop an in-flight turn, pending question, or review; the replacement daemon
reattaches to the worker's journal. If a target is lost, Mjolnir can restore a
verified recovery checkpoint on a new target.

See [durability and recovery](/durability/) for what survives a restart or
target loss.

### Enforce independent review before push

T3 Code has a detailed pull request and diff experience, and can generate a
review guide on request. Mjolnir adds a configurable push gate: up to three
reviewer slots inspect committed changes, and the Git pre-push hook blocks an
unreviewed tree. Review runs in separate child sessions, so you can use
different models or profiles from the one that wrote the change. An optional
relation-brief writer can map how changed code connects to the rest of the
repository before reviewers start.

The gate is available for primary sessions using Claude Code, Codex, DSH, Kimi
Code, or Antigravity. Review requires a committed Git checkout; untracked
changes are not part of the review. A clean verdict advances the reviewed
boundary. Findings, documented overrides, and baseline updates have separate
states, so a later push cannot silently reuse a stale clean result.

See [code review](/turn-review/).

### Keep GitHub activity visible

T3 Code can watch pull request checks and wake an agent when new activity needs
attention. Mjolnir also has a separate [GitHub Watch](/github-watch/) service
for watched GitHub issues and pull requests, alongside its agent sessions.

### Work across several repositories with shared project memory

T3 Code manages projects and worktrees and can link several pull requests to a
thread. Mjolnir bundles define a multi-repository workspace: the repositories
are provisioned together, one is the primary directory, and the workspace can
be checkpointed, moved, and restored as a unit.

Project memory follows the project across sessions and machines. Mjolnir also
indexes prior conversations in SessionWiki and offers `mj-memory` tools such as
`search_history` and `read_session`, so an agent can look up work from earlier
sessions. T3 Code has useful cross-thread message search; Mjolnir adds a
persistent project context and agent-facing history tools alongside it.

See [workspaces and bundles](/workspaces-bundles/) and
[session lifecycle](/sessions/).

### Delegate through Mjolnir-owned child sessions

T3 Code supports subagents, but their lifecycle and visibility depend on the
provider. Mjolnir's `mj-agents` MCP tools give supported parent harnesses a
shared way to start child sessions, follow their reports, and cancel them.
`spawn_worker` starts a child on the parent's target using the model and effort
configured for the chosen task type (`straightforward` for bounded work or
`subtle` for work that needs more judgment). When orchestrators are enabled
(`--orchestrators`), `spawn_orchestrator` and `list_targets` let the parent
launch a standalone child in its own environment on a selected target. Finished
children can be parked; mailbox messages can reach a child during a turn, and
child artifacts can be fetched for the parent.

The child is a Mjolnir session with its own worker and status. This gives the
parent one task and result workflow across the harnesses that expose Mjolnir's
delegation tools. Native delegation remains available where a harness offers
capabilities that Mjolnir does not replace.

See [session lifecycle](/sessions/) and [profiles and harnesses](/profiles/).

### Use a terminal dashboard, direct Web UI, HTTP API, or ACP

Mjolnir's native Rust terminal dashboard is the primary control surface. Its
browser Web UI gives you the same sessions from a desktop browser or phone; it
does not require a separate hosted control plane. Over Tailscale HTTPS, the
Web UI can use Web Push without a Mjolnir vendor relay. The interactive
[Notifications Inbox](/notifications/) keeps requests and completed activity
visible when you return.

The documented bearer-token [HTTP API](/api-reference/) and `mj` CLI let
scripts and other agents create sessions, queue prompts, wait for outcomes,
and inspect work. `mj acp` presents Mjolnir as an ACP agent to an editor or
other ACP client, so sessions created by that client still use Mjolnir targets,
workers, checkpoints, and history.

See the [terminal surface](/terminal-surface/), [Web UI](/web-viewer/),
[HTTP API](/api-reference/), and [ACP agent](/acp-agent/).

## Side-by-side

| | T3 Code | Mjolnir |
| --- | --- | --- |
| **Primary model** | Server-backed threads and projects; each environment owns its files, agents, and state. | Durable logical sessions separated from profiles and execution targets. |
| **Harnesses** | Claude Code, Codex, Cursor, OpenCode, Grok Build, Antigravity, Kiro, Pi, Muse Code, fx, and ACP agents. | Eight built-in harnesses: Claude Code, Codex, Kimi Code, Grok Build, Muse Code, OpenCode, DSH, and Antigravity. |
| **Surfaces** | Electron desktop, web, native iOS and Android, plus CLI. | Rust terminal dashboard, Web UI/PWA for desktop and mobile browsers, CLI, HTTP API, and ACP endpoint; no native desktop shell. |
| **Execution targets** | Providers run on the machine hosting the selected environment; worktree and provider isolation depend on setup and harness. | Bare local/SSH, Podman, Docker, Apple container, SSH containers, and EC2-backed hosts. |
| **Session movement** | Switch providers within a thread and delegate to linked environments; a thread remains owned by its environment. | Move a logical session between compatible targets and profiles, including across harnesses, from a verified checkpoint. |
| **Restart behavior** | Client disconnects leave server work running. Restarting the server stops active turns; native resume depends on the provider. | Per-session workers keep turns, questions, and reviews running through daemon restart or upgrade. |
| **Workspace shape** | Project checkout and per-thread Git worktrees; can link pull requests from multiple repositories. | Bundles provision and checkpoint several repositories together, with a primary repository and shared project memory. |
| **Review** | Inline diff and PR review UI, check watching, and on-demand review guides. | Configurable independent review before push, enforced by Git hook for Claude Code, Codex, DSH, Kimi Code, and Antigravity. |
| **GitHub activity** | Pull request and check watching. | Separate [GitHub Watch](/github-watch/) for watched GitHub issues and pull requests. |
| **Delegation** | Subagents and child views vary by provider. | Mjolnir-owned child sessions, task tiers, status, mailbox delivery, parking, and artifact fetch for supported harnesses. |
| **Notifications** | Mobile push alerts through T3 Connect. | TUI and Web Inbox, terminal alerts, and Web Push over Tailscale HTTPS without a Mjolnir relay. |
| **Usage and quota** | Usage and account-limit dashboards, with resume at a reported reset for supported providers. | [Usage dashboard](/usage-and-quota/) with account pacing/projections and, when Jev is enabled, automatic continuation for recognized quota stops (moving long-window stops to another eligible profile of the same harness, or scheduling resume when a reliable reset is within 16 hours). |
| **Scheduled automation** | Product-level scheduled and webhook-triggered tasks. | Session-scoped timers and worker-local cron tools (`mj-claude` `cron_create`/`cron_list`/`cron_delete` on Codex, OpenCode, DSH, and Grok, plus `schedule_wakeup`) run inside live sessions; no product-level cron or webhook task runner—drive external schedules through the CLI, HTTP API, or ACP. |
| **License** | MIT. | GPL-3.0-only. |

## When T3 Code is the better fit

Choose T3 Code when:

- You want an Electron desktop app or native iOS and Android apps.
- Its broader provider set matters to you, especially Cursor, Kiro, Pi, or fx,
  or you rely on an ACP registry agent.
- You value its built-in diff, Git hosting, pull request, issue, and review UI.
- You want scheduled or webhook-triggered tasks managed by the same product.
- You prefer an MIT license.

Mjolnir is a different control plane, not a replacement for every part of
T3 Code. It does not provide T3 Code's native desktop or phone apps, and it
does not try to reproduce its pull request and issue browser.

## Switching from T3 Code

1. [Install Mjolnir](/install/) and follow the [quickstart](/quickstart/).
2. Create a profile for the harness and account you want to use, then choose a
   [target](/targets/): a bare local checkout, a disposable container, SSH, or
   EC2. Use [profiles and harnesses](/profiles/) to review account and
   permission behavior.
3. Import a native Claude Code or Codex session with `mj import` if you want
   to continue that harness conversation. This imports native harness history,
   not a T3 thread record. For T3-only conversation context, start from the
   existing repository and include a short handoff in your first prompt. See
   [import a native session](/sessions/#import-a-native-harness-session).
4. Set up the [Web UI](/web-viewer/) and [Notifications Inbox](/notifications/)
   if you want browser or phone access. Tailscale HTTPS can provide direct
   remote access and Web Push.
5. Review [Usage and quota](/usage-and-quota/) and [GitHub Watch](/github-watch/)
   for account pacing, quota recovery, and GitHub activity.
6. Configure [code review](/turn-review/), or use the
   [HTTP API](/api-reference/) and [ACP agent](/acp-agent/) to connect your
   existing automation or editor.

For the full product boundaries and supported runtimes, start with
[What is Mjolnir?](/overview/), [targets](/targets/), and
[durability and recovery](/durability/).

