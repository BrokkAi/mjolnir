---
title: What is Mjolnir?
description: Understand Mjolnir's purpose, boundaries, supported coding harnesses, and execution targets.
---

Mjolnir (`mj`) is a session manager for coding agents that provisions their
execution environments and lets you continue work across harnesses, accounts,
and machines. It supports Codex, Claude Code, Kimi Code, Grok Build, Muse
Code, OpenCode, DSH, Antigravity, MiniMax Code, and (experimental) GitHub
Copilot CLI and Mistral Vibe through the Agent Client Protocol (ACP),
with a terminal dashboard and personal Web UI.

Choose a harness account independently from the target where it runs. Mjolnir
provisions containers or instances, synchronizes credentials, and can move the
session to another compatible target or harness. Same-harness resume restores
native session state; cross-harness resume preserves the visible conversation
and repository state and supplies a condensed handoff to the new harness.

Mjolnir is designed for the point where “one agent in one terminal” stops
scaling: several accounts, several repositories, several machines, and work
that should continue after the terminal window closes.

Mjolnir 2.x is a new product generation. It is a session control plane, not a
continuation of the 1.x interactive client. Concepts and configuration from a
1.x installation should not be copied into a version 2 configuration.

## How the pieces fit together

A Mjolnir installation has four main parts:

1. The **controller daemon** owns the local session database, provisions
   targets, synchronizes credentials, and serves the Web UI.
2. A **target** is the place where a session runs: a local checkout or clone, a
   container or a named SSH machine, including a persistent EC2 host.
3. A **session worker** runs on that target beside the selected harness. It
   owns the durable command queue and event journal, so it does not depend on
   an attached terminal client.
4. The **terminal dashboard** and **Web UI** are clients
   of the daemon. Detaching a client does not stop the session.

A profile selects a harness account, and a target selects the execution
boundary. Managed container sessions use a bundle (a named set of
repositories) describing the
repositories in their workspace; bare sessions instead select an existing
project directory, which may be a plain local folder. See [Profiles and harnesses](/profiles/), [Workspaces and
bundles](/workspaces-bundles/), and [Targets](/targets/).

## Goals

Mjolnir is built to:

- run many concurrent sessions and keep their prompts, output, and queued work
  durable;
- pair unrestricted agent modes with disposable, isolated targets;
- checkpoint a session into a verified recovery archive and resume it on a
  freshly provisioned target;
- keep one canonical harness profile on the controller while synchronizing an
  allowlisted subset into live sessions;
- show sessions, target capacity, account quota, and credential status in one
  control plane;
- fail visibly when a checkpoint, target operation, or version boundary cannot
  be proved safe; and
- remain usable by people through the terminal and web surfaces, and by coding
  agents through machine-readable diagnostics and a scriptable CLI.

## Non-goals

Mjolnir deliberately does not try to be all of the following:

- **A coding agent.** It does not plan work, edit code, or select a model on
  your behalf. The configured harness does that.
- **A privileged host installer.** It does not install Podman or Docker, edit
  subordinate-ID mappings, create AWS networking, or make an SSH host
  reachable. `mj doctor` checks prerequisites and reports remediations.
- **A machine-cloning tool.** It does not copy an entire home directory into a
  target. Shell startup files, SSH and GPG keys, editor state, cloud
  configuration, and arbitrary package credentials are outside the profile
  staging contract.
- **A multi-user team service.** One per-user daemon owns the session store.
  The Web UI is a personal remote control with one viewer trust domain,
  not an authorization system for a team.
- **A scheduler.** Mjolnir reports target capacity but does not load-balance or
  reject work based on utilization.
- **An in-place target manager.** Disposable containers and instances are
  rebuilt from recovery archives. Packages and files outside the declared
  workspace are not durable target state.
- **A best-effort format converter.** Unsupported relay and recovery formats
  are rejected rather than partially restored.

## Supported harnesses

These are the integrations Mjolnir ships today:

| Harness | Config value | Credentials | Quota view | Native state in checkpoints | Guardian approvals on raw targets |
| --- | --- | --- | --- | --- | --- |
| Codex | `codex` | Yes | Yes | Yes | Yes |
| Claude Code | `claude` | Yes | Yes | Yes | Yes |
| Kimi Code | `kimi` | Yes | Yes | Yes | Yes (Mjolnir guardian) |
| Grok Build | `grok` | Yes | Yes | Yes | Yes |
| Muse Code | `muse` | Yes | Yes | Yes | Yes |
| Muse Code (native ACP) | `muse-native` | Yes | Yes | Yes | Yes (Muse's approval judge) |
| OpenCode | `open-code` | Yes | No | Yes | Yes (Mjolnir guardian) |
| DSH | `dsh` | API key | No (usage-priced, shows `API`) | Yes | Yes (Mjolnir guardian) |
| Antigravity | `antigravity` | Google login | Yes | Yes | Yes (Antigravity guardian) |
| MiniMax Code | `mcode` | API key | Yes | Yes | Yes (Mjolnir guardian) |
| Copilot CLI (experimental) | `copilot` | GitHub login or token | No | Yes | Yes (Mjolnir guardian) |
| Mistral Vibe (experimental) | `vibe` | Mistral browser sign-in or API key | No | No | Yes (Mjolnir approvals) |

“Native state” means Mjolnir can resume the harness's own session when the
same harness is selected again. A cross-harness resume instead restores the
workspace and supplies a size-bounded handoff derived from the canonical
transcript. See [Durability and recovery](/durability/).

Antigravity uses its own guardian and reviewer on raw targets.
Kimi Code, OpenCode, and DSH have no reviewer of their own and run commands on
the host without a sandbox. On a raw target that keeps configured approvals
the [Mjolnir guardian](/security/#the-mjolnir-guardian) reviews each action
they ask about, using the same harness and model. The `muse` adapter currently
accepts one workspace root, so use either a one-repository bundle or one bare
project directory, without attached directories; `muse-native` accepts
additional roots.

## Supported machines and runtimes

A machine is a host: `local` (this computer) or `ssh` (a named host, including
EC2 hosts created with `mj ec2 create`). A runtime says how the session runs on it.

| What you get | Runtime | Machine | Execution policy | Session boundary |
| --- | --- | --- | --- | --- |
| Local checkout or isolated clone | `bare` | `local`, on a Linux, macOS, or native Windows controller host | Configured approvals | Existing directory or independent clone under `.mj/clones/` |
| Podman container | `podman` | `local`, on Linux, WSL2, or native Windows with a Podman machine | Unconstrained | Disposable container |
| Docker container | `docker` | `local`, with a reachable Linux Docker daemon, including a VM on macOS | Unconstrained | Disposable container |
| Apple container | `apple-container` | `local` or an `ssh` machine, on macOS 26+ with Apple silicon | Unconstrained | Disposable container |
| Remote checkout or isolated clone | `bare` | an `ssh` machine, a named Linux host | Guardian or unconstrained | Existing directory or independent clone on that host |
| Podman over SSH | `podman` | an `ssh` machine | Unconstrained | Disposable remote container |
| Docker over SSH | `docker` | an `ssh` machine | Unconstrained | Disposable remote container |

“Configured approvals” means the harness profile remains in control of its
approval behavior. “Unconstrained” means Mjolnir deliberately selects the
harness's full-access mode and relies on the runtime boundary to contain the
blast radius. The exact controls and data boundaries are documented in
[Security boundaries](/security/).

Use a bare local target when you specifically want the agent to operate on
your machine under its normal approvals. Use a container for a disposable
full-access environment. Use SSH or EC2 when the work needs a different host,
architecture, or capacity pool. Per-runtime requirements are collected in
the [Targets guide](/targets/).

The controller, viewer, and local bare worker run on Linux, macOS, and native
Windows as a [preview](/install/#native-windows-preview). On macOS, Apple
container, Docker through a Linux VM, and remote targets are also available.
Native Windows runs container and SSH targets and local bare sessions,
including managed clones under `.mj/clones/<session id>`; a Windows host reached
over SSH still runs only in its selected checkout.

## Where to go next

- [Install Mjolnir](/install/) and follow the [Quickstart](/quickstart/) for a
  first session.
- Read [Terminal surface](/terminal-surface/) to learn the dashboard and its
  global keys.
- Review [Security boundaries](/security/) before selecting an unconstrained
  or remote target.
- Read [Durability and recovery](/durability/) before relying on a session for
  unattended work.
- Explore [Notifications](/notifications/), the [Usage Dashboard and quota](/usage-and-quota/), [delegation](/sessions/#how-mjolnir-sub-agents-work), and [GitHub Watch](/github-watch/).
