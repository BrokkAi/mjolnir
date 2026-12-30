---
title: Custom container images
description: What a container image must provide to work with any local or SSH container runtime.
---

Mjolnir uses `ghcr.io/brokkai/mjolnir/session-base:latest` for container
sessions by default. That image is Mjolnir's Ubuntu 24.04-based default
session image, with pinned Node.js and agent harnesses preinstalled. Use
`mj image build` to build a per-bundle image from the
repository's mise recipe or set a target's `image` to a custom image that
meets the contract below. [Daemon-container mode](/daemon-container/) has
its own image and configuration.

## The entrypoint

mj starts a session's container detached, running `sh -c 'trap "" ...; exec sleep infinity'`
as its command (the trap makes signals sent to the container's main process do nothing), and runs every later command — the worker upload, Git, the harness,
and the ACP bridge — with `exec` against that running container. Your image
needs a POSIX shell and a `sleep` binary on `PATH`. It does not need any
particular process supervisor or init system beyond that.

## Git and GitHub CLI

If `git` or `gh` is missing, Mjolnir installs both itself the first time a
session needs them, using whichever of `apt-get`, `dnf`, `yum`, or `apk` it
finds, and configures `gh auth git-credential` as the HTTPS credential helper
for `github.com` and `gist.github.com`. That auto-install needs root or
passwordless `sudo` inside the container, plus one of those package managers.

If your image runs as a non-root user with no `sudo`, or uses a different
package manager, bake `git` and `gh` into the image yourself. Either way,
`gh` is what lets HTTPS Git pushes work using the GitHub token Mjolnir syncs into
the session (see [Container targets](/containers/)).

Git 2.39.5 or later is required inside the container, as on the controller and
on SSH bare targets. The auto-install takes whatever Git the image's package
manager offers, so base the image on a distribution that ships Git 2.39.5 or
later (Debian 12 or newer, for example), or install a newer Git yourself.

Mjolnir gives the harness its Git settings through a worker-owned configuration
file, named by `GIT_CONFIG_GLOBAL`. That file includes the session user's own
global configuration first, so image and user settings still apply, and then
points the `github.com` and `gist.github.com` credential helpers at the
worker's `gh` wrapper. A file is used because some harnesses drop
credential-shaped variable names from the processes they start, which would
deliver only part of an equivalent environment setting.

In a session with GitHub credentials, Git settings it inherits through
`GIT_CONFIG_COUNT` or `GIT_CONFIG_PARAMETERS` move into a second
worker-owned file, which `GIT_CONFIG_PARAMETERS` includes. Git applies that variable after every
configuration file, so these settings still outrank a repository's own, as
they do outside Mjolnir. The file ends with the same credential helpers, so an
inherited setting cannot replace them.

## ACP bridges

For each harness, Mjolnir first looks for an image-baked bridge binary on
`PATH`: `codex-acp`, `claude-agent-acp`, `kimi`, `grok`, `opencode`, or `dsh-acp`. If it doesn't find
one, the worker installs Mjolnir's exact pinned artifact into a leased cache.
Codex, Claude Code, and DSH use `npm ci`; the other harnesses use their direct
artifacts or pinned packages. Mjolnir reuses compatible Node.js and npm from the
image, or downloads and verifies its pinned Node.js into the user's cache with
its own HTTPS client. DSH needs Node.js 24.9 or newer; when the image lacks a
compatible runtime, Mjolnir supplies managed Node.js 24.24.0. Harness
installation does not require `curl`, `tar`, or a shell-based vendor installer.
Codex also uses the pinned installation when the image's bridge version differs
from Mjolnir's pin. Selection and installation finish before the worker starts
an ACP session.

Pinned Node.js releases for Linux are glibc builds. A musl image must provide
its own compatible Node.js 22+ runtime or an image-baked bridge; Mjolnir
reports the missing glibc loader before downloading an unusable archive.

An image-baked `opencode` must be OpenCode 2, because each session imports its
logins with `opencode auth import` before it starts.

The default Mjolnir session image bakes `@brokkai/dsh-acp@0.8.4`. On a custom
image, Mjolnir reuses a compatible `dsh-acp` on `PATH` when available;
otherwise it installs the pinned npm package into its managed harness cache.
The package bundles the release binaries and pinned DSH runtime and needs
Node.js 24.9 or newer. Mjolnir supplies managed Node.js 24.24.0 when the image
does not have a compatible runtime. Linux needs glibc 2.34 or newer, so musl
images such as Alpine cannot run DSH.

Baking the bridges into a custom image avoids that installation cost.
Codex images should install the bridge version pinned by
Mjolnir and set `CODEX_PATH` to the installed Codex executable so the bridge
runs the selected provider.

Mjolnir-owned worker and bridge commands are started with the environment the
worker discovered, not under a login shell of their own. Images must therefore
expose required tools on their ordinary process `PATH`; PATH setup that exists
only in a user dotfile is visible only if the image user's own shell reads it
during the worker's startup probe. The documented `!command` surface always runs
the command through `bash -lc`, so a custom image must also provide `bash` on
`PATH` for that surface to work. Those commands intentionally use the session
user's shell environment.

On the session's `PATH`, the entries from the image user's shell come before
those that only the image's `ENV PATH` declares. Empty and relative entries in
the image's `PATH` are left out. If Mjolnir runs a harness with the image's
Node.js, the directory of that Node.js comes first. A `PATH` set in the target's
or profile's environment is used as written, without the image's entries.

A login shell can still drop the image's entries. If the image's `/etc/profile`
sets `PATH` itself, commands run through `bash -lc` do not see them. For those
commands, also add the directories to `PATH` in a script under
`/etc/profile.d`.

Mjolnir can install Muse Code and its ACP adapter on demand. To bake them
into a custom image, place `muse-acp` on `PATH` and set `MUSE_CLI` to the
absolute path of the native `muse` executable. The managed installer's
`go/internal/harnessinstall/assets/muse/runtime.json` lists the pinned version of
the native binary and its platform checksums.

## Project tools

After the clone, the worker installs each repository's mise recipe (see
[Project environments](/project-environments/)) in your image too. It uses a
`mise` on the image's `PATH` if there is one; otherwise it downloads Mjolnir's
pinned static mise, which runs on glibc and musl images alike. Images that
set `MISE_DATA_DIR`, `RUSTUP_HOME` or `CARGO_HOME` keep their values, so tools
you preinstalled with mise are reused. Repositories without a recipe leave
your image's environment untouched. `[bootstrap.packages]` needs root or
passwordless `sudo` and a package manager mise supports.

Tools can also be pinned in a global mise configuration. A session uses the
login account's `~/.config/mise` (`/root/.config/mise` in a Podman session). If
that directory is missing or empty, and there is one with files under the `HOME`
the container was created with (`/home/hel/.config/mise` for Podman), the session
uses that one instead. It does not combine the two. Every harness and every
command it runs gets the choice as `MISE_CONFIG_DIR`. To choose another
configuration, set `MISE_CONFIG_DIR` or `MISE_GLOBAL_CONFIG_FILE` in the image or
the target's environment.

If `MISE_DATA_DIR` is unset, tools a session finds or installs with mise live in
`/var/lib/hel/mise` when a repository has a recipe, and otherwise in the login
account's own mise directory, normally `~/.local/share/mise`. This is the same
for every harness.

Mjolnir starts its own Node-based bridges with the Node it resolved for them,
not whichever `node` comes first on `PATH`, so a project that pins an older
Node does not affect the harness.

## Workspace and Mjolnir's own files

Sessions work under `/workspace`. Separately, Mjolnir writes its own session
relay binary and a staged, allowlisted copy of the harness profile
(credentials, config, skills, and similar) under `/var/lib/hel/` inside the
container — for example `/var/lib/hel/workers/<session-id>` and
`/var/lib/hel/profiles/<session-id>`.

New Podman session containers run as uid and gid `0:0` in the default rootless
user namespace. Container uid 0 maps to the host account running Mjolnir, and
Mjolnir sets `HOME=/home/hel` when it creates the container to keep Git and
home-based tools on the reference image's existing home path. Harness profiles
remain staged under `/var/lib/hel/profiles/<session>`. Uploaded workers and
profiles are owned by the container's configured user before their permissions
are restricted. Existing containers keep their recorded image user and HOME
when resumed; Podman exec inherits both from the container configuration.
Docker and Apple container continue to run as the image's configured user; on
those engines, that user needs write access to `/workspace` and `/var/lib/hel`.

Images need `chown` and `stat -c '%u:%g'` (GNU coreutils and BusyBox both
provide these). The reference image creates `/workspace` and `/var/lib/hel`
before switching to its `hel` user; rootless Podman's uid-0 mapping makes these
directories writable to new Podman sessions without changing image-layer
owners.

## Browser tests and profiling tools

Nothing in the container contract requires either, but the reference image bakes
both in for consistent availability. This avoids depending on runtime package
installation, which may be unavailable with Docker or Apple container's
configured image user.

Playwright's Chromium needs a set of X11, GTK, and font shared libraries that
most base images omit. The reference image installs them with
`npx playwright@<version> install-deps chromium`, pinned to the same Playwright
version `tests/e2e/web/package.json` uses, and pre-installs the Chromium
headless shell into `PLAYWRIGHT_BROWSERS_PATH=/ms-playwright` so a test run
needs no network. Only the shell is baked in, which is what a `headless: true`
config launches; add `npx playwright install chromium` yourself if you need
headed Chromium. If your image skips all of this, run
`npx playwright install --with-deps chromium` inside the session before browser
tests, which needs root or passwordless `sudo`.

For optional local coverage analysis, the reference image carries the
`llvm-tools-preview` rustup component, pinned `cargo-llvm-cov`, and `lcov` so
`genhtml` can render lcov output.

The reference image also carries `perf` (Debian's `linux-perf`),
`cargo-flamegraph`, `samply`, and `heaptrack`. `perf` depends on the
host kernel and runtime policy as well as the image: it needs
`kernel.perf_event_paranoid` set to 1 or lower on the host, or an environment
that already provides the required capability. Mjolnir has no configuration
key for adding container capabilities or arbitrary runtime arguments.

## Resource metrics

mj samples `/sys/fs/cgroup` (`memory.current`, `memory.max`,
`memory.swap.current`, `memory.swap.max`, `cpu.stat`, `cpu.max`) inside the
container to drive the CPU and memory numbers in the resource pane. This
needs cgroup v2. If those files aren't readable, the sampling command
fails, and Mjolnir silently drops that failed sample instead of raising an
error — the session keeps running normally, but the resource pane won't show
current numbers for it. Nothing about running the container or the session
itself depends on cgroup v2 being present.

## What you can't override

The container-template configuration exposes exactly seven keys: `image`,
`platform`, `cpus`, `memory`, `environment`, `pull_policy`, and
`workspace_storage`. Pull policy applies to Podman, Docker, and Apple container
targets. All three participate in background image downloads and eligible
moving-tag refreshes, including SSH Podman and Docker targets; launch also
evaluates the configured policy. Non-default workspace
storage is Podman-only; Docker and Apple targets reject it.
There's no configuration key
for arbitrary extra container-runtime arguments. Mjolnir derives the
rest of the run command itself — the generated container name and the
`dev.mj.session`, `dev.mj.managed`, and `dev.mj.instance` ownership labels it uses
to find and recover its own containers later — and validates that nothing can override
those before starting a container.

## Example target

```toml
[targets.podman]
kind = "podman"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
# Selects the image platform and the matching mj worker architecture.
platform = "linux/amd64"
cpus = "8"
memory = "32g"

[targets.podman.environment]
# Extra container environment variables, merged in at container start.
RUSTFLAGS = "-D warnings"
```

Use `kind = "docker"` under a `[targets.docker]` table for the same image
contract on Docker.
