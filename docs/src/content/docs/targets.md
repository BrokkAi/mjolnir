---
title: Targets
description: Compare local, container, SSH, and AWS execution targets and choose the right isolation, project, resource, and lifecycle model.
---

A runtime is a named execution template under `[targets.<id>]`, and it names
the machine it runs on under `[machines.<id>]`. A session combines one
[profile](/profiles/), one target, and either a configured
[bundle](/workspaces-bundles/#bundles-define-managed-projects) or an existing
project directory. The target decides where work runs, what isolation
contains unrestricted agent actions, how the workspace is created, and what is
removed after a verified stop.

Local target choices are supplied automatically, and no setup command is
required. Sessions run on this computer until you give Mjolnir somewhere else
to run them.

## Run on another machine

Choose **Add machine** and enter the machine's SSH destination, as you would
after `ssh`: `user@host`, `host:port`, an `ssh://user@host:port` address, or a
`Host` from your SSH configuration. **Add machine** is in each place that lists
where a session can run:

- on the dashboard's Targets pane, at the right of its heading row, and in
  the menu under its title (**Add machine…**);
- on the target step of the new-session, Resume and Move wizards
  (**Add machine…**), and, when a wizard skips that step because there is
  only one runtime, on the step it lands on instead, beside a line that says
  where the session runs;
- in the command palette (**Add machine**);
- in the Web UI and desktop app, on the Targets page and under the target list
  of New session;
- in the desktop app, under **Where sessions run** at the bottom of the
  sidebar and on the empty window.

The destination is all Mjolnir needs. It names the machine after the host
(`builder` for `ubuntu@builder.example.com`) and fills in the host, the user
and, when you give one, the port. The connection is plain OpenSSH, so keys and
jump hosts come from your SSH configuration; the machine's page in
**Settings → Machines** also has a key file and extra SSH arguments.

Mjolnir asks the machine what it can run as soon as you enter the destination,
with one SSH call, and the machine's page shows the answer under its settings.
A machine that answers gets a runtime for each thing found there: a bare
worker, and Podman, Docker or Apple container where one is installed. A
machine that does not answer is named with the reason and the fix, for example
installing your public key with `ssh-copy-id`; **Test** on its page asks again
once you have fixed it.

Save, and the new runtimes appear in the Targets pane and in the wizards. A
wizard you left to add the machine opens again on its target step; in the Web
UI and desktop app, **Back to New session** or **Back to Targets** returns you
once the machine is saved. Whenever the configuration gains a machine, from any
of these or from an edit of `config.toml`, the daemon asks it what it runs in
the background, and a notice says what it runs or why it runs nothing.

## Use another runtime on this computer

Install Podman or Docker (or Apple container on Apple-silicon macOS 26).
Mjolnir finds the engine at its next check and lists a runtime for it; nothing
needs configuring. Until then the new-session wizard and the Targets page say
that no container engine was found here and that installing one is all it
takes. **Detect runtimes** asks this computer and every machine at once, adds
what each now runs, and says why it left anything out. It is on **Settings →
Runtimes** in the terminal and the Web UI, and in the Web UI and desktop app
also on the Targets page and under New session's target list. **prefix+s
Settings → Runtimes** changes a runtime's image, size and permissions, and
turns one off.

## What Mjolnir checks

Mjolnir checks what is there when the dashboard starts, each time you open
the new-session or resume picker, and when the configuration gains a machine,
in the background. It looks at this computer directly and at each SSH machine
with one SSH call, and adds what is
new: a runtime for every engine a machine newly runs (Podman, Docker, Apple
container, or a bare worker), on every machine. The pickers list only what the
latest check found there. Nothing is shown as "checking": until an answer
arrives the picker shows the last one, and the list changes only when an
answer does. A runtime that is gone, such as Docker that stopped or a host that
did not answer, is left out and named under the list with the reason and the
fix; a standard local runtime whose engine was never installed is left out
without a line of its own, and when none of them is installed one line says
so. A machine that still has no runtime says why in Settings, in
the picker and in `mj doctor`. Launching still checks the runtime, so one that
disappears after the last check is refused with its reason.

A runtime you do not want stays off with `enabled = false`; detection never
adds back a kind the machine already has configured, enabled or not:

```toml
[targets.builder-docker]
enabled = false
kind = "docker"
machine = "builder"
```

Settings → Runtimes has the same Enabled checkbox. A disabled runtime is left
out of every picker and refused by launch, resume and move; sessions already
on it keep running. Dashboard **prefix+shift+r** refreshes host capacity and
checks again what is there. So does **Refresh** in the menu
under the dashboard's Targets title (click the title, or press `.` while the
pane has focus). The same menu's **Add machine…** asks for a new machine's SSH
destination, its **Runtimes…** opens Settings → Runtimes, and its
**Machines…** opens Settings → Machines. The optional `mj doctor --smoke`
command exercises container creation and removal.

## Capability matrix

| Runtime | Machine | Isolation boundary | New-session project | Supplemental directories | Resource choice | Target lifecycle |
| --- | --- | --- | --- | --- | --- | --- |
| `bare` | `local` (Linux, macOS, or native Windows controller machine) | none | Existing local directory, optionally an isolated Git clone | no | host-owned | Machine and user-selected directory persist; a managed clone is archived and retired on suspend. |
| `bare` | an `ssh` machine (named remote Linux host) | none beyond host/account | Existing remote Git directory, optionally an isolated clone | no | host-owned | Host and user-selected directory persist; the managed clone and staging areas are retired on suspend. |
| `podman` | `local` (Linux, WSL2, or native Windows with a Podman machine) | rootless container | Bundle | copy-on-write or read-only mounts | CPU and memory | Container and workspace storage are removed after verified stop. |
| `podman` | a Linux `ssh` machine | rootless container | Bundle | remote-host copy-on-write or read-only mounts | CPU and memory | Remote container and workspace storage are removed after verified stop. |
| `docker` | `local` with a Linux Docker daemon (including a VM on macOS, or Docker Desktop on native Windows), or an `ssh` machine | Docker container | Bundle | copy-on-write or read-only OverlayFS views | CPU and memory | Container and managed workspace volume are removed after verified stop. |
| `apple-container` | `local` (Apple-silicon macOS 26+) | Apple container VM | Bundle | read-only mounts | CPU and memory | Container is removed after verified stop. |
| `apple-container` | an `ssh` machine (Apple-silicon macOS 26+) | Apple container VM on the remote Mac | Bundle | remote-host read-only mounts | CPU and memory | Remote container is removed after verified stop. |

“Verified stop” means Mjolnir has created a recovery archive and checked its
SHA-256 on the controller before tearing the resource down. See
[Durability and recovery](/durability/).

## Harness versions

Mjolnir installs and caches its pinned harness runtimes for every bare session,
on this machine, on an SSH machine, and on an EC2 instance. Every session uses
a staged copy of the selected profile's allowlisted files and credentials,
while its runtime is managed independently
of commands such as `codex` installed for native terminal use. Containers use
the runtimes supplied by their image.

New workers use the versions shipped with your Mjolnir build. Upgrade an
existing session's worker to adopt those versions; running workers retain their
current runtime until upgraded.

## Execution policy

Mjolnir selects approval behavior from the runtime, then translates it into the
chosen harness's controls. *Guardian* means the agent asks (or an automatic
reviewer decides) before risky actions; *yolo* means it may act without asking,
which is safe only inside a sandbox:

| Runtime | Effective policy |
| --- | --- |
| `bare` on `local` | Preserve the profile and harness's configured approvals. |
| `bare` on an SSH machine, `permissions = "guardian"` | Preserve configured approvals. |
| `bare` on an SSH machine, `permissions = "yolo"` | Unconstrained. |
| Every container runtime | Unconstrained inside the isolation boundary. |

The unconstrained translation is Codex `agent-full-access`, Claude Code
`bypassPermissions` with its sandbox disabled, Kimi Code `auto`, Grok Build
always-approve with its sandbox disabled, and OpenCode
`"permission": "allow"` in `opencode.json`. DSH selects dsh-acp's
`permission_mode` `allow`. Those all approve every action;
Kimi's mode happens to be named `auto` but is not a risk-selective guardian.
Muse instead stages `:ask-me`, selects `allowAll` approvals, turns
muse-acp's auto-review off, and disables only the sandbox
(`--disable-sandbox`), so it runs without permission checks like the others.
Muse's guardian on raw
targets is that same review with the sandbox kept on.

Codex, Claude Code, Grok Build, Muse Code, and Antigravity bring their own
guardian to raw targets. Claude Code's guardian is its Auto mode unless the
profile sets [`claude_permission_mode`](/profiles/#choose-claudes-permission-mode)
to Accept edits or Manual. Kimi Code asks before tools according to its
permission rules, OpenCode asks before every tool call that can reach outside
the workspace (a hook Mjolnir adds; OpenCode's own default asks for nothing),
and DSH, with dsh-acp's `permission_mode` `ask`, asks before every write,
command, and MCP tool call. None of the three has a
sandbox or a reviewer of its own, so the
[Mjolnir guardian](/security/#the-mjolnir-guardian) reviews each of those
requests on a session of the same harness and model that may only read, and
hands the request to you when it cannot decide. Read [Security boundaries](/security/)
before choosing a raw or `yolo` target.

## Bare runtimes

A bare runtime selects an existing absolute project directory rather than a
bundle. A local bare runtime accepts a plain folder; an SSH bare runtime
requires a Git project. Bare runtimes do not accept supplemental directory
attachments or container resource sizing.

To start something new, enter a folder that does not exist yet and select
**Create a new GitHub repository here**. See
[Start a project from scratch](/workspaces-bundles/#start-a-project-from-scratch).

On `local`, that directory need not be a Git checkout, Git need not be
installed, and a new repository does not need its first commit. Such a folder
is a project in its own right, identified by its path, and the whole session
works in it. Nothing about it is captured in a checkpoint and no restore touches
its files, because the folder belongs to you and not to a managed checkout. A
committed Git checkout is still required wherever Mjolnir has to clone or move
the project into a bundle workspace, and on SSH targets, which address a
project by the repository it shares with its sessions.

Review captures changes from Git history, so a session in a local directory
without a committed checkout is created with review off. The New Session
review page says so before you create it, `mj new` prints the same notice, and
`/review status` in the session gives the reason. `/review` reports that it has
no Git changes to capture.

Git 2.39.5 or later is required on the controller and on SSH bare targets.
`mj doctor` checks both locations. Before-push review cannot review merged
work when Git is older.

### Bare on this machine

```toml
[targets.localhost]
kind = "bare"
```

`machine` defaults to `local`, so it is omitted.

The directory must exist locally. For a Git project, the final review offers
**Create isolated checkout**. It is checked by default for a primary checkout
and unchecked for an existing linked worktree; you can change either choice.
When checked, Mjolnir creates a separate checkout under
`.mj/clones/<session-id>` as an independent clone, starting on the remote default
branch (or the source's current branch without a remote) and preserving the selected
subdirectory. Its commits and branch changes do not move refs in the source checkout.
Uncommitted source changes stay in the source checkout.

Uncheck it to use the selected directory directly. The choice survives stop
and resume. Plain directories are used directly with the checkbox disabled.

Local bare runs on a Linux, macOS, or native Windows controller. It uses the
native `mj-worker` installed beside `mj` (`mj-worker.exe` on Windows), so no
Linux worker is needed for it. Container and remote targets still need a static
Linux worker; see [Install](/install/). A local bare session on a Windows
controller can create, suspend, resume, and retire a managed clone under
`.mj/clones/<session id>`; a Windows host reached over SSH still runs only in
the selected checkout.

There is no process, filesystem, or network isolation between the harness and
your controller account. The harness runs from a staged copy of the configured
profile home, as on every target, but that copy isolates only its own state: the
harness can still read your whole home directory, the profile home included. Use
this target only when you trust both the agent and its approval configuration.

### Bare on an SSH machine

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"
workspace_prefix = ".local/share/hel/workspaces"

[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

The wizard validates an existing Git directory on the remote host. The same
**Create isolated checkout** choice and defaults apply on that host. The remote
machine persists across sessions. Mjolnir-created clones and worker/profile staging
areas are lifecycle-managed; a linked worktree you selected yourself remains
yours. `workspace_prefix` controls a separate per-session lifecycle/cleanup
path, not the selected project or its linked-worktree location. It names a
directory below the login's home, such as `~/workspaces`, or an absolute path
below the root, such as `/srv/workspaces` (`C:\workspaces` on a Windows
machine). When you add a machine, or change its prefix or operating system,
Mjolnir refuses to save a prefix that no session could use.

The host does not need a preinstalled harness bridge. Workers install and reuse
the exact harness version pinned by Mjolnir in the remote user's cache; a
compatible `dsh-acp` already on `PATH` may also be reused. Node-based harnesses
reuse a compatible Node.js runtime from the host; DSH requires Node.js 24.9 or
newer, and Mjolnir supplies managed Node.js 24.24.0 when needed. Kimi, Grok,
Muse, and OpenCode install from checksum-verified artifacts downloaded by
Mjolnir; they do not require `curl`, `tar`, or a shell-based vendor installer.
Mjolnir never uses sudo to add these prerequisites or falls back to another
harness executable from the remote `PATH`.

`permissions` accepts `guardian` or `yolo` and defaults to `guardian`. The
machine's SSH connection fields include `identity_file` and `extra_args`. See
[SSH and SSH Podman](/ssh/) for host prerequisites, connection checks, and
workspace cleanup.

### Writable directories

An agent that asks for approvals may write its project and Mjolnir's build
caches. `writable_paths` adds directories of the machine a bare runtime runs
on, such as a tool's cache or a data disk:

```toml
[targets.builder]
kind = "bare"
machine = "builder"
writable_paths = ["~/.cache/my-tool", "/srv/data"]
```

Each entry is a full path in that machine's own form, or starts with `~/` for
the login's home directory there. In the dashboard it is **Writable
directories** under Settings → Runtimes. A change applies when a session next
starts or resumes.

The setting is the same for every profile and harness that uses the runtime:

- A directory that does not exist on the machine is left out, and the session
  says so.
- If a directory's file system does not respond, such as a network mount that
  is down, the session does not start. The error names the directory. Restore
  the file system, or remove the directory from the setting.
- Grok Build, Copilot and the npm version of Muse take a single directory, so
  they cannot use the setting. Mjolnir says so.
- A runtime with `permissions = "yolo"` does not limit writes, so it ignores
  the setting.
- Agents treat these directories as extra workspaces and may load instructions
  or skills found there. List caches and data, not code you do not trust.

A container sees only the directories you attach to it, so container runtimes
do not take `writable_paths`. [Attach the directory](/containers/) instead.

A profile can also allow paths in the harness's own settings. Those name
directories on this machine, so only `bare` runtimes on `local` use them. See
[Paths in a profile](/profiles/#paths-in-a-profile).

## Container targets

All container targets use an image and accept optional `pull_policy`,
`platform`, `cpus`, `memory`, and target `environment`. If `image` is omitted,
they use `ghcr.io/brokkai/mjolnir/session-base:latest`, Mjolnir's Ubuntu
24.04-based default session image with pinned Node.js and agent harnesses
preinstalled. Mjolnir installs the worker in each session. After cloning, the
**Install project tools** step uses mise to install the repository's declared
tools, including versions in `rust-toolchain.toml` and `.nvmrc`.

Use [Project environments](/project-environments/) to declare tools and
`mj image build` to publish an image with those tools already installed. A
project image assignment overrides the target image for its platform. See
[Container targets](/containers/) and [Custom images](/custom-images/).

### Podman

```toml
[targets.podman]
kind = "podman"
```

Rootless Podman 4.0 or newer runs on Linux or WSL2, and on native Windows through a Podman machine. It is the only runtime with configurable workspace backing:
a named volume by default, the container layer, or a host path managed through
an operator-supplied helper. Rootful Podman and a manually configured remote
connection are not supported; on Windows, Mjolnir uses the machine's rootless
connection itself. See [Podman](/podman/).

### Docker

```toml
[targets.docker]
kind = "docker"
```

Docker requires a reachable Linux daemon. Mjolnir owns a managed volume for the
session workspace and uses managed OverlayFS volumes for writable supplemental
directories. Podman's `workspace_storage` override is not accepted. See
[Docker](/docker/).

### Apple container

```toml
[targets.apple]
kind = "apple-container"
platform = "linux/arm64"
```

Apple's `container` CLI requires Apple silicon and macOS 26 or newer.
Supplemental directories are mounted read-only; writable OverlayFS views and
Podman workspace-storage overrides are unavailable. See
[Apple container](/apple-container/).

An `apple-container` runtime on an `ssh` machine runs on that Mac. This lets a
Linux controller, or an Intel Mac, reach the Apple-silicon Mac beside it:

```toml
[machines.mac]
kind = "ssh"
host = "mac.example.com"
user = "dev"

[targets.mac-apple]
kind = "apple-container"
machine = "mac"
```

Settings › Runtimes offers that runtime when the probe finds Apple-silicon
macOS 26 or newer with a working Apple container installation. Mjolnir starts
a stopped service when launching a session.

### Podman on an SSH machine

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"

[targets.remote-podman]
kind = "podman"
machine = "builder"
```

The machine carries the SSH connection; the runtime carries every Podman
container field. The container and any workspace volume live on the remote host. Supplemental
directory sources are therefore paths on that remote host, not paths on the
controller. See [SSH and SSH Podman](/ssh/).

Podman requires a Linux host. On a Mac reached over SSH, use Docker or Apple
container. Mjolnir adds the directories from `/etc/paths`, `/etc/paths.d` and
Homebrew's Apple silicon prefix after the SSH session's own `PATH` so those
commands are available without editing shell startup files.

## AWS EC2

Create a persistent Podman host with `mj ec2 create <instance-type> --zone us-east-1a --cpus 4 --memory-gib 8`.
It adds an SSH machine and Podman target. Sessions share that host and its build
cache; closing a session removes its container. `mj ec2 list --region us-east-1`
lists managed hosts and `mj ec2 destroy <name> --region us-east-1` terminates one.
See [AWS EC2](/aws/) for storage, ZFS, networking, and lifecycle options.

## Bundles, clones, and workspace roots

Managed targets—Podman, Docker, Apple container, SSH Podman, SSH Docker, Apple
Container over SSH—clone a configured bundle into a new session
workspace. `primary_repo` is the agent's working directory and every other
repository is an additional ACP workspace root. Every repository clones its
network fetch remote's default branch. A controller-side `local` path supplies
only its configured network fetch and push destinations; no Git connection
back to this checkout is created.

Local and SSH bare sessions instead choose an existing project directory.
A single-repository isolated session can move into a raw local worktree when
its source repository is available and contains the archive's prerequisite
history.

A local session can move or resume the other way, into an isolated target, when
its checkout is a whole Git checkout on this machine with a network remote
(`https` or `ssh`). The target clones that remote and the session's unpushed
commits, staged, unstaged, and untracked files are restored over the clone. A
checkout with no network remote stays bare-only: add a remote (`git remote add
origin <url>`) or keep resuming on a bare target. A subdirectory of a checkout,
an SSH-hosted checkout, and a multi-repository bundle cannot become one
checkout either way. A plain local folder has no repository to clone from, so
it also stays bare-only.

Muse Code supports one ACP workspace root, so it requires a single-repository
bundle or one existing bare project directory, with no supplemental directories.
See [Workspaces and bundles](/workspaces-bundles/) for repository validation,
dirty state, Git caching, and project memory.

## Supplemental directories

The terminal new-session and resume flows can attach directories that are not
part of the bundle. Each attachment has an absolute source, a unique safe
absolute destination, and a read-only choice. The default destination is
`/mnt/<source-name>`.

| Target | Source location | Writable request |
| --- | --- | --- |
| Local Podman | Controller host | Podman's isolated overlay view. |
| Local Docker | Controller host | Managed OverlayFS volume. |
| Apple container | Controller host | Downgraded to read-only. |
| SSH Podman | Remote container host | Podman's isolated overlay view. |
| Local/SSH bare | — | Unsupported. |

For Podman and Docker, NFS, SMB, FUSE, FAT-family, and existing overlay
filesystems cannot safely host the requested overlay. Mjolnir detects these and
forces the attachment read-only, reporting the reason. Sources must be absolute
directory paths, and destinations must be unique safe absolute paths without
parent traversal.

Attachments are per-session state in `mj.sqlite3`, not target fields in
`config.toml`. They can be changed for the next explicitly created environment through the
command palette (**prefix+:**) → **Container settings** where supported. See [Session lifecycle](/sessions/).

## CPU, memory, and instance sizing

To see how much CPU, memory, and disk each host has left before you launch,
run `mj hosts` (see the [CLI reference](/cli-reference/)); the Targets pane
shows the same figures.

A container session with no size of its own gets the default: the project's
configured `cpus` and `memory`, else the target's, else the size remembered for
that physical host, else 4 CPUs and 8 GiB, never more than the host has. The
terminal wizard shows this default until you type a size. Checking **Save as default sizing** on a new
session makes that session's choice the remembered size for the host. The
minimum accepted size is 2 CPUs and 4 GiB. A size you type overrides the
default. Use **Container settings** to edit a session's size in whole CPUs and GiB.

If you change only the size, Mjolnir can update the session's own Podman or Docker container without waking a parked worker. Clearing an override restores the target's default size. Removing limits entirely or changing attached directories may require you to confirm a replacement. If the session has no container, the settings apply on its next creation. Host capacity counts the applied size.

The EC2 host instance type is chosen when the host is created. Bare targets
use the host directly and have no Mjolnir resource limit.

These choices are capacity controls. Mjolnir sums the CPU and memory limits of
live containers that share a physical host, reserving one fifth of physical
RAM (at least 2 GiB) for the operating system. CPU overcommit always produces
a warning and the launch proceeds. RAM overcommit also proceeds with a warning
for Docker and Podman: cgroup limits are ceilings that an
idle container does not use. Only Apple `container` targets treat RAM as a hard
commitment, because their VMs do not return freed memory to macOS. For those
targets, compression, swap, and reclaimable memory do not increase the budget;
an unavailable or incomplete budget refuses the launch. Create, resume, and
move share this policy. Mjolnir never stops or suspends sessions automatically.

## Image pull policy

Container `pull_policy` accepts:

| Value | Launch behavior |
| --- | --- |
| `auto` | Use the existing image. A missing image is downloaded when the daemon starts; eligible moving tags are also refreshed hourly. Apple resolves it during provisioning. |
| `always` | Refresh during launch. |
| `newer` | Refresh when the runtime supports a newer-only check; Docker treats it as `always`. |
| `missing` | Pull only if absent. |
| `never` | Never pull; fail if absent. |

Refreshing an image leaves running containers unchanged. New sessions use the
refreshed image; existing sessions require **Upgrade container and restart…**
and explicit acknowledgment of writable-layer loss. Restart retains the current
container and filesystem. Digest references remain pinned and
versioned tags remain cached under `auto`: the daemon downloads either one once
if the host lacks it, then only checks that it is still there. A `localhost/`
or `local/` image cannot be downloaded from a registry, so a missing one is
reported once as a failure rather than retried into a notice every hour. Only
`never` keeps an image out of the daemon's startup download.

## Target environment versus profile environment

For container targets, `[targets.<id>.environment]` becomes environment inside
the target container. `[profiles.<id>.environment]` configures the harness and
ACP bridge. AWS and bare target variants do not accept a target environment
table, but profile environment still applies to their workers.

Do not write secrets into either table as plain strings: `config.toml` is
copied and read as ordinary configuration. Write `{ from_secret = "NAME" }` to
read `secrets.toml` beside it, or `{ from_env = "NAME" }` to read the daemon's
environment; see [Secrets](/configuration/#secrets-secretstoml). Use the
harness login flow for provider credentials and the controller's GitHub token
flow for GitHub access. See [Profiles and harnesses](/profiles/).

A plain-string target environment entry is passed to the container engine as
`--env`, so the container records it. An entry that names a secret is not: the
engine never sees its value, so `podman inspect` and the daemon's session
records hold only the reference. Mjolnir reads the secret each time a worker
launches and delivers it to the worker, the harness, and its shells through the
session's private `launch.json`. A secret you rotate therefore takes effect at
the session's next Restart, and a reference that no longer resolves stops that
launch with an error naming it.

The one thing a secret-sourced entry does not reach is Mjolnir's own
provisioning commands, which run in the container before its worker exists
(installing Git and cloning the project). Put a value those commands need, such
as a proxy setting, in the table as a plain string.

## Full field reference

The examples above intentionally omit optional connection and storage fields.
Use the [Configuration reference](/configuration/) for every accepted field,
exact defaults, and validation constraints. Use
[Troubleshooting](/troubleshooting/) when a target appears configured but fails
its doctor check or launch.
