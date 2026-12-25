---
title: Container targets
description: Set up a disposable container target for Mjolnir and start your first isolated session.
---

## What container targets give you

Each session on a container target runs in its own disposable, labeled
container with one of these runtimes: Podman on Linux, WSL2 or native Windows
with a Podman machine, Docker with
a reachable Linux daemon (including a VM on macOS or Docker Desktop on native
Windows), or Apple's `container`
runtime on macOS 26 or newer on Apple silicon. These runtimes can run on the
controller host or on a supported host over SSH. Container isolation always
selects Mjolnir's `unconstrained` execution policy. The `permissions` setting is
only available for a bare runtime on an SSH machine. Mjolnir translates the policy into the
selected harness's own control: Codex `agent-full-access`, Claude Code
`bypassPermissions`, Kimi Code `auto`, Grok Build's `--always-approve` launch
flag, OpenCode's `"permission": "allow"` config setting, or DSH's
`permission_mode` `allow`.
Muse stages `:ask-me`, selects `allowAll` approvals, turns muse-acp's auto-review
off, and disables only the sandbox (`--disable-sandbox`), so it runs without
permission checks like OpenCode. The `muse-native` adapter selects its
`allowAll` mode and starts `muse acp` with `--disable-sandbox`. Every other harness's control approves every call. Note that Kimi Code's
mode is named `auto` but is not a guardian policy that approves only low-risk
calls.

Bare localhost sessions preserve configured approvals. Codex, Claude Code,
Grok Build, Muse Code, and Antigravity expose guardian modes. Kimi Code,
OpenCode, and DSH do not: they ask before tools (OpenCode under a hook
Mjolnir adds, DSH before every write, command, and MCP tool call) and run
every command directly on the host without
a sandbox, so the [Mjolnir guardian](/security/#the-mjolnir-guardian) answers
those requests.

A container session's repository content always comes from a network clone. A
local session that runs the agent in a directory on this machine can still move
or resume into a container: Mjolnir re-snapshots that checkout, the container
clones the checkout's own network remote, and the snapshot restores the
checkout's unpushed commits and its staged and unstaged changes to tracked files
over the clone at `/workspace/<session id>/<directory name>`. Each session gets its
own directory under `/workspace`, so two sessions on one host never work at the
same path; sessions whose container was created before this version keep the
shared `/workspace`. Untracked files, files Git ignores, and anything
outside the checkout do not travel, and a checkout with no network remote cannot
become a container workspace. See
[Resume a local session into a container](/sessions/#resume-a-local-session-into-a-container).

Suspending a session first writes and verifies a recovery archive, then removes
that exact container. No mutable session workspace persists past the session
except what the recovery archive captured and whatever you pushed to a
remote. Mjolnir may retain read-only Git objects in the host clone cache described
below.

Podman and Docker sessions, local or over SSH, mount a separate private
disk-backed volume at `/tmp`. Temporary files use the host filesystem directly
instead of the container's writable overlay, without consuming a tmpfs memory
allocation. The directory has the usual `1777` permissions and works with
nonroot image users. An explicitly attached directory at `/tmp` keeps its
configured behavior.

Temporary files are excluded from checkpoints. Suspending or destroying the
session removes its container and temporary volume. Daemon upgrades, normal
Restart agent and storage-preserving container upgrades retain existing temporary
storage and files. Older containers keep their original mount layout; Restart
never silently creates a new container to change that layout.

For Podman sessions using a workspace volume or host-managed workspace storage,
the mount covers `/workspace/<session id>`; the parent `/workspace` directory
itself remains on the container's writable overlay. Legacy sessions whose
recorded workspace is `/workspace` keep that mount location. Keep durable
results inside project repository directories: arbitrary files elsewhere on
the workspace volume are not checkpointed.

## Prerequisites

Install each runtime you want to use as a target:

- **Rootless Podman 4.0 or newer** on Linux or WSL2. See
  [Podman for Mjolnir](/podman/) for installation and verification steps.
- **A Podman machine** on native Windows, for example from Podman Desktop. See
  [Native Windows](/podman/#native-windows).
- **Docker with a reachable Linux daemon**, including Colima on macOS and
  Docker Desktop on native Windows. See [Docker for Mjolnir](/docker/) for its
  OverlayFS and lifecycle contract, and [Native Windows](/docker/#native-windows).
- **Apple's `container` CLI** on macOS 26 or newer on Apple silicon.

Linux controller releases require glibc 2.28 or newer. Session workers are
separate static musl binaries: both Linux architectures are bundled beside
`mj` as `mj-worker-<arch>-unknown-linux-musl`. The controller selects and uploads
the worker matching the container or remote host. macOS bundles include a
native `mj-worker`, and the native Windows archive carries `mj-worker.exe`, for
local bare sessions.

## Session images

The default session image is `ghcr.io/brokkai/mjolnir/session-base:latest`,
Mjolnir's Ubuntu 24.04-based default session image with pinned Node.js and
agent harnesses preinstalled. Mjolnir installs its matching worker in the
session.
After cloning, **Install project tools** asks mise what the repository's
recipe and version files, such as `mise.toml`, `rust-toolchain.toml` and
`.nvmrc`, declare that the image lacks. The harness starts at once and the
missing tools install in the background; the agent is told when the install
starts and when it ends. A failed tools install produces a visible notice with
the log path.

Declare dependencies in [Project environments](/project-environments/). To
avoid installing them in every new container, use `mj image build` to publish
a project image and `mj image status` to check its assignment. Project images
override the target's image for their platform. You can also set a target's
`image` directly; see [Custom images](/custom-images/).

Local and SSH Podman containers receive `--cap-add=PERFMON`. Rootless Podman
profiling also needs the host's `kernel.perf_event_paranoid` set to 1 or lower
and a seccomp profile that permits `perf_event_open` with `CAP_PERFMON`.
Install profiling tools in the project's recipe when needed.

## The daemon image

Mjolnir publishes `ghcr.io/brokkai/mjolnir/daemon` for `linux/amd64` and
`linux/arm64` for [daemon-container mode](/daemon-container/). Releases use
an immutable version tag and development builds use `:latest`. The image
carries Mjolnir and its worker. Mjolnir installs harnesses on demand.

Quota checks run beside the daemon and never start a container. Codex, Grok
and Claude Code use an installed CLI on the host's `PATH`; Grok also finds the
copy in its profile's `bin` directory. If the CLI is missing, Mjolnir prepares
the same pinned managed installation used by bare workers. If preparation
fails or the platform is unsupported, the quota report explains why the
harness is unavailable. Quota checks do not cause the release image to be
pulled.

Older `[quota] runtime` values (`auto`, `host`, `podman`, and `docker`) are
accepted but ignored and dropped when the configuration is saved. When the
daemon runs in a container, it prepares and runs quota checks inside that
container. Claude Code on macOS reads its login from the host's Keychain.

The daemon image carries the matching session worker at
`/opt/mjolnir/mj-worker` and records its build identity in the
`org.brokk.mjolnir.worker-build` label. For session images that need a worker
installed, Mjolnir copies the matching binary from beside `mj`.

## Upgrading sessions

Upgrading `mj` reconnects to compatible existing workers and preserves their
containers. Supported worker-only upgrades happen inside the existing container
under the worker's atomic idle reservation. New sessions use the new default
image; existing sessions keep their image until an explicit user operation.
An explicit container upgrade uses the target's resolved image and installs
its project tools after the checkout is reattached.
**Restart agent** always retains the current container and its filesystem.

**Upgrade container and restart…** is available from the session menu and as an
alternative in the Restart dialog when a newer configured image is available.
Review the current and target images before accepting. The upgrade reattaches the
same workspace, temporary and build cache mounts. It transfers private worker
journal and harness state separately, without reconstructing the workspace from
a checkpoint. Files in the container writable layer, including manually installed
packages, may be lost; a checkpoint does not preserve the whole environment.

Busy workers finish accepted work first. Pending upgrades survive daemon
replacement, do not delay daemon handoff and can be cancelled before replacement
begins. A failed upgrade retains its storage and recovery intent. Owned local and
SSH Podman/Docker containers with independently mounted writable workspaces are
supported. Layer-only workspaces (including default Docker workspaces), transient
copy-on-write mounts, borrowed child containers, Apple containers and unsupported
engine overrides produce a preservation error before stopping the worker.

Use `mj upgrade-container --session <id>` to preview, add
`--acknowledge-writable-layer-loss` to queue, or use `--cancel` to cancel a pending
request. The [HTTP API](/api-reference/#container-upgrades) exposes the same
preview, acknowledgment and cancellation semantics.

## Choose a runtime in the UI

Create a session and choose a local runtime in the target picker. Mjolnir checks
its availability in the background and blocks unavailable choices. Start a
stopped service, then press **prefix+shift+r** to recheck.

Use **prefix+s Settings → Runtimes** to override the container image,
resource defaults, or environment, or to add an SSH or EC2 connection.

A plain image such as `ubuntu:24.04` still works if you enter it here: Mjolnir
installs Git and GitHub CLI through the image package manager and downloads
Node and harness artifacts itself the first time a session needs them. That
work runs inside each new container, which slows down the start of the session.
A prebuilt project image avoids repeating project tool installation.

Container targets default to `pull_policy = "auto"`. Podman and Docker launches
do not wait on a registry under that default: they start from the image the host
already has and pull only when the host has no copy at all.

A few seconds after the Mjolnir daemon starts, it downloads every configured
container image the host does not have, so your first session does not wait on
the registry. Local Podman, local Docker, SSH Podman, SSH Docker, Apple
container, and Apple container on an SSH machine all take part. The dashboard
shows "Downloading image ..." while a download runs and "Image ... is ready"
when it finishes. If you create a
session while its image is still downloading, the session shows a "Pull image"
stage and waits for that download instead of starting a second one.

The daemon also refreshes eligible remote `:latest` images once an hour and
removes the dangling images each pull leaves behind. Versioned tags and digest
references are downloaded once if absent and then only checked, because their
content cannot change. A `localhost/...` image cannot be downloaded at all; if
it is missing, the daemon reports that once rather than every hour.

Set `pull_policy` beside `image` to `always`, `newer`, `missing`, or `never`
when a target needs an explicit policy. On Podman and Docker, `always` or
`newer` pulls during launch and is refreshed hourly in the background. Apple
evaluates the policy during provisioning. Only `never` keeps an image out of
the startup download entirely. Existing running containers are never replaced
in place.

## Git clone cache

Local Podman, local Docker, SSH Podman, SSH Docker, Apple container, and Apple
container on an SSH machine all cache GitHub repository objects under the
container host user's `~/.cache/mjolnir/git`. Before launch, Mjolnir refreshes a
bare mirror and creates an isolated session snapshot whose immutable objects
are shared with ordinary filesystem hardlinks. The snapshot is mounted
read-only and the normal in-container clone borrows its objects, so branch
selection, checkout filters, and image-specific Git behavior remain
unchanged.

This is an optimization rather than a prerequisite. If host Git, credentials,
or local hardlink cloning are unavailable, Mjolnir reports the cache miss and uses
the ordinary network clone. The first launch still populates the complete
mirror. Mjolnir removes session snapshots after their container, removes mirrors
unused for 30 days, and enforces a 20 GiB least-recently-used soft cap. The
cache can contain objects from private repositories and is created with
user-only permissions. You can remove `~/.cache/mjolnir/git/mirrors` while no
launch is updating it; do not remove the `sessions` directory while managed
containers are running.

## Verify with `mj doctor`

```console
mj doctor --json
```

This prints a machine-readable array of prerequisite checks. Resolve every
check reported as `fixable` — each one includes what's wrong and how to fix
it — then run `mj doctor --json` again. Repeat until none remain. The set of
checks Mjolnir runs is still growing, so treat the `fixable` status as
authoritative rather than checking for specific check names.

Once every check passes, run the same command with `--smoke` for an
end-to-end test: it creates and removes a disposable container, confirming
the full path works beyond static prerequisite checks. For Docker, this also
verifies a temporary directory attachment. It checks copy-on-write and volume
cleanup on native Linux Docker, and read-only access on VM-backed Docker.

```console
mj doctor --json --smoke
```

## First session

```console
mj
```

This opens Mjolnir's terminal surface. Press **Create** or **prefix+c** from
anywhere for the full new-session wizard.
It walks you through picking a profile, a target, and a bundle.

Before launch, you can size the container's CPU and memory allocation. Until
you type a size, the wizard shows the default: the project's configured size,
else the target's, else the size remembered for that physical host, else 4 CPUs
and 8 GiB, never more than the host has. The project is chosen after the
target, so the review step shows the final default and where it comes from. The
smallest accepted allocation is 2 CPUs and 4 GiB. Check **Save as default
sizing** to remember the session's size for that physical host; leave it
unchecked to keep the previous default.

Mjolnir also shows how much CPU and RAM remains after accounting for every
live container on the physical host and a reserve for the host operating
system. CPU overcommit produces a warning and the launch proceeds. Docker and
Podman also allow RAM overcommit with a warning, including on a Mac: their
limits are ceilings, not memory reserved by idle containers. Only Apple
`container` targets refuse RAM overcommit, because their VMs do not return
freed memory to macOS. Create, resume, and move use the same policy. Mjolnir
does not stop sessions automatically.

The wizard ends on a review screen where you can add, edit, or remove
attached directories before launch. Each attached directory has an access
mode:

| Mode | Effect |
| --- | --- |
| `ro` (default) | The container can read the directory but not change it. |
| `cow` | The container writes to a private copy-on-write overlay. Your host directory never changes. |
| `rw` | The container's writes go straight to your host directory. |

Podman and Docker build `cow` from OverlayFS, which some filesystems cannot
host. When Mjolnir finds a source on NFS, SMB, FUSE, a FAT-family filesystem,
or another overlay, the wizard doesn't offer `cow` for it, and an existing
`cow` attachment is mounted read-only instead, with a notice while the
session launches. Apple container and Docker through a VM file share also
mount `cow` attachments read-only, on both local and SSH hosts. Explicit
`rw` attachments stay writable.

New rootless Podman session containers run as uid and gid `0:0` in Podman's
default user namespace. Container uid 0 maps to the account running Mjolnir,
so read-write attachments, the workspace, and the mbx cache are writable and
files created there belong to you on the host. Mjolnir sets
`HOME=/home/hel` when creating these containers. A root login shell can reset
`HOME` to `/root`, the root account's passwd home; Mjolnir writes inherited Git
identity and behavior settings to `/home/hel/.gitconfig`. The worker's
session-global Git config includes that file by absolute path, independent of
the worker or harness `HOME`. The include path is stored with the worker launch
settings and is applied when a worker restarts, resumes, or upgrades. Harness
profiles remain staged under `/var/lib/hel/profiles/<session>`. This avoids
copying and changing ownership of image layers. Existing containers keep the
user and HOME recorded when they were created; Podman exec uses those saved
defaults when a stopped legacy session resumes, and the same absolute Git
config include applies. Docker and Apple container keep their existing
image-user behavior.

## Build cache (mbx)

Rust sessions on Podman and Docker container targets can share one
[mbx](https://github.com/jdx/mr-boxington) build cache per container host when
that Linux host has mbx 1.22.0 or newer installed. mbx wraps Cargo: it looks each compiler action up in a
content-addressed store and restores the cached output instead of recompiling.
The second session to build a project on a host reuses the first one's work.

Mjolnir turns this on for a session when all of the following hold:

- The target is Podman or Docker, local or over SSH, including the Podman
  target of an EC2 host made with `mj ec2 create`. Apple `container` and bare
  targets never get a build cache.
- The primary repository has a `Cargo.toml` at its root. A Cargo workspace in
  a subdirectory is not detected.
- The resolved cache directory is on a filesystem that supports reflinks, which
  is what makes restoring a cached output nearly free.
- The container host has mbx 1.22.0 or newer. A missing or older installation
  leaves sessions on that host without the shared cache.

The cache directory lives on the container host and is mounted read-write into
the container at the same absolute path. Nothing else of Mjolnir's is stored in
it. Each session gets its own copy of the host executable at `mbx` under its
worker directory, which the container engine copies on the container host
(never through the machine running Mjolnir), checks in the container for the
expected version, and renames into place before installing mbx's Cargo
launcher. The copy is refreshed whenever the session's worker is started,
upgraded or restored, so a host mbx upgrade reaches a running session at its
next such restart; a running build keeps the executable it already opened. If
native mbx is absent or too old, the session runs without the cache. Nothing is
synchronized between hosts, and Mjolnir never runs mbx garbage collection: the
host's own mbx and the automatic collection inside containers are the only
collectors.

Containers read a snapshot of the host's mbx configuration, taken each time a
session's worker is launched and stored in the container's own control
directory (`/var/lib/hel/mbx-config`), which the shared mount does not cover.
The snapshot keeps `cache_dir` and `[target] root` at the values the container
was created with, because only those paths are mounted. Edit the rest of the
host configuration as usual; sessions pick the change up at their next restart.

Leave the linker out of the host configuration: any mbx linker selection, managed (`mold@<version>`) or `path:`, makes rustc
link through `clang`, so every image on the host would need clang, and a
`path:` linker would also have to exist at that path inside each image. A
project that wants a faster linker selects a managed one in its workspace
`.mbx.toml` and installs clang through its
[project recipe](/project-environments/):

```toml
# .mbx.toml at the repository root
[linker]
default = "mold@2.42.1"
```

### Settings

Caching is enabled by default where supported. Configure it under
**Machines → [machine] → Build caches** in Settings, or search for
**mbx**, **cache**, or **build cache**. Each machine controls the cache shared
by its container runtimes:

| Setting | Default when blank |
| --- | --- |
| Enabled | On when the host has compatible mbx and the cache filesystem supports reflinks. |
| Cache directory | The directory reported by the host's mbx configuration. A missing or too-old mbx does not get a fallback cache. |
| Cache size limit | The host's own mbx configuration. Configure limits on the machine with mbx. |
| Concurrent compile permits | The host's mbx scheduler setting, shared by all builds on the machine. |
| Compile admission memory budget | The host's mbx scheduler setting. This weights concurrent compile admission; it is not a hard memory cap. |

The two scheduler controls are under
`[machines.<id>.build_cache.scheduler]` in `config.toml`. Leave either blank
to use mbx's own default. The configuration reference documents the accepted
memory sizes and the `none` option.

Opening a machine's build cache page asks its host for these values, so each
blank field shows what a session there would actually use, such as
`/mnt/fast/mbx-cache`. When sessions on that host run without the cache, the
page says why. If mbx is missing or too old, install or upgrade it from
**Settings › Setup › Machines**.

`mj doctor` checks the native mbx version on each configured Podman or Docker
host when the build cache is enabled. A missing or too-old version produces a
warning that sessions will run without the shared cache and points to **Settings
› Setup › Machines**. The warning does not make doctor fail because the cache
is optional.

When the host has `~/.config/mbx/config.toml`, Mjolnir stages a private copy of
it for the session and links it into the container so mbx uses the host's own
settings. If that file
relocates `[target] root` outside the cache directory, that directory is
mounted read-write at its own path too.

Inside the session, `cargo` is a small launcher that invokes the session's
mbx through its supported Cargo-shim mode; mbx finds the image's real Cargo
underneath. The session PATH also includes an `mbx` launcher for that same
cache copy.
`mbx stats` reports what the cache holds.

## Two useful facts

If the `gh` CLI on the machine running Mjolnir is authenticated, and neither
`[github] session_token_path` nor `[github.app]` is configured, Mjolnir
continuously syncs its active GitHub token into every live session, unless the
session was created without GitHub credentials. That includes local and remote
containers, EC2, raw SSH targets and raw sessions on this machine, and lets
`gh` and HTTPS Git pushes work without copying SSH keys. The token never goes
into a recovery archive. Every target that receives it is therefore inside the
token's trust boundary; see [Credential synchronization and
exclusion](/security/#credential-synchronization-and-exclusion). A slopcop
login on that machine reaches every live session except raw sessions on this
machine, which read that login directly, so an agent can run `slopcop` checks
there without signing in again.

If Mjolnir or the host crashes, containers it was managing can be orphaned —
still running, but no longer tracked in Mjolnir's state. Use `mj recover` to
find and reclaim them:

```console
mj recover scan --json
mj recover adopt --session <session-id> --target <target-id>
mj recover destroy --session <session-id> --target <target-id> --confirm <session-id>
```

`scan` lists managed containers that exist but aren't in Mjolnir's state. `adopt`
reconnects one back into Mjolnir as a tracked session; add `--profile` and
`--bundle` when the orphan predates Mjolnir's ownership markers and can't be
matched to a profile and bundle automatically. To remove a container without
adopting it first, use `destroy`. The `--confirm` value must repeat the session ID
exactly. If this Mjolnir instance has no ownership record for the container,
it stops only the worker and names the container it kept. The container can
keep running.
If a session has more than one
container on the target, `adopt` and `destroy` also need `--resource` with the
container's name, which is the last column of `mj recover scan`.
