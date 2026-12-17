---
title: Install Mjolnir
description: Install the Mjolnir 2 controller and its bundled workers on Linux, macOS, WSL2, or native Windows.
---

Mjolnir's controller runs on Linux, macOS, and native Windows as a preview (see [Native Windows](#native-windows-preview)); on Windows, a Linux distribution under WSL2 also works.

The release installer is the simplest route. The npm package and the Homebrew formula install the same release bundle. Mjolnir is written in Go, and a release is one build of it for each platform; to work on Mjolnir itself, see [Build from source](#build-from-source). If your `mj` is version 3.1.0 or older, see [Moving from a Rust release](#moving-from-a-rust-release).

## Release installer

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | bash
```

The installer selects the release for the current Linux or macOS architecture, verifies the downloaded artifacts against their published checksum sidecars (a release without them is refused), and installs them in `~/.local/bin` by default. A release bundle contains:

- `mj`, the terminal controller and CLI
- `mj-voice-worker`, used for local dictation
- static x86_64 and ARM64 Linux session workers for remote and container targets
- on macOS, a native `mj-worker` for local bare sessions (the native Windows archive carries `mj-worker.exe`)

On Linux, `mj` and `mj-voice-worker` load the system's glibc through the
standard GNU loader; only the session workers are static binaries. Alpine and
other musl distributions are not controller release targets.

Mjolnir keeps its sessions in PostgreSQL. The daemon downloads a server of its
own the first time it starts, from GitHub and checked against a pinned digest,
and runs it privately; there is nothing to install or to set up. On Linux that
server needs glibc 2.34 or newer. On an older system, install PostgreSQL 16 or
newer with the package manager and Mjolnir uses its programs. To use a server
you already run, see [State database](/configuration/#state-database-database).

Install Git 2.39.5 or later on the controller. Mjolnir uses Git on the host
and on SSH targets; `mj doctor` checks the local Git version and configured
SSH bare targets. Older versions cannot review merged work before push.

If `~/.local/bin` is not already on `PATH`, the installer offers to update the detected shell profile. Open a new shell before running `mj`, or add the directory to `PATH` yourself. The installer's last line tells you to run `mj`; see [First run](#first-run).

Pin a release or choose another destination with environment variables:

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_VERSION=vX.Y.Z bash
```

Replace `vX.Y.Z` with the release tag you want to install.

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_INSTALL_DIR="$HOME/bin" bash
```

`MJOLNIR_INSTALL_DIR` takes precedence over the compatible `INSTALL_DIR` variable. The script also accepts `MJOLNIR_GITHUB_OWNER` for a different release owner, `GITHUB_TOKEN` for authenticated GitHub API requests, and `PROFILE` to select the shell profile it may update.

Re-run the installer to update or repair an installation. Its checksum cache avoids downloading an unchanged archive again.

## Moving from a Rust release

Releases up to v3.1.0 were built from Mjolnir's original Rust source. Every later release is the Go build: the same `mj`, daemon and workers, reading the same configuration and data, published under the same archive and package names for Linux, macOS and Windows.

An installed Rust `mj` needs nothing done to it. Its ordinary update check (see [Keeping Mjolnir current](#keeping-mjolnir-current)) finds the next release and asks `Upgrade now? [Y/n]` as for any other release; answering `y` installs the Go build in place and restarts into it. This holds for release-installer, npm and Homebrew installs alike. The new `mj` replaces the running daemon, sessions keep running, and each session's worker moves to the new build once the session is idle.

**The move is one way.** The Go build upgrades the store when its daemon first opens it, and a Rust `mj` cannot open that store afterwards. One that meets it, whether left open in another terminal or installed again on top, refuses it (`Mjolnir database schema 189 requires at least build schema 189 ...; this build supports 188`) and exits; the Go daemon and its sessions keep running. Back up the data directory before upgrading if you may want to return to a Rust release.

Two things that existed for the Rust build are gone:

- **Cargo is no longer an install channel.** No further version is published to crates.io, so an `mj` installed with Cargo stays on its last version and is never offered an update. Install with the release installer, npm or Homebrew instead, and remove the old `mj`, `mj-worker` and `mj-voice-worker` from Cargo's binary directory (normally `~/.cargo/bin`) so that they do not shadow the new ones on `PATH`.
- **There is no choice of build.** v3.1.0 offered the Go build for Linux beside the Rust one, chosen with **Settings → Advanced → Implementation** (`advanced.implementation` in `config.toml`) or with `MJOLNIR_IMPLEMENTATION=go` for the installer. Both are gone: the setting no longer appears, and a value left in `config.toml` or on an installer command line is ignored. A v3.1.0 Go install upgrades like any other.

In daemon-container mode (`daemon.runtime = "podman"` or `"docker"`) the daemon runs the release's container image, which is the Go build of the same release as the `mj` that starts it.

## Moving to PostgreSQL

Releases before the move to PostgreSQL kept the sessions in a SQLite file, `mj.sqlite3`, in the data directory. The first daemon of a newer release converts it when it starts, after checking that everything arrived. Clients show the progress; a large history can take several minutes, and sessions keep running meanwhile. If the conversion is interrupted, the next start begins it again.

The old file stays where it is, marked so that no earlier release opens it. You can delete it once the sessions look right. As with every upgrade of the store, there is no way back to an earlier release, except from a backup of the data directory made before.

## Native Windows (preview)

Every release also publishes `brokk-mjolnir-<tag>-x86_64-pc-windows-msvc.zip`,
with `mj.exe`, `mj-voice-worker.exe` and the same static x86_64 and ARM64 Linux
session workers. The x64 build also runs on Windows on ARM through emulation.
Install it from PowerShell:

```powershell
irm https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.ps1 | iex
```

The installer requires the release's SHA-256 sidecar and installs into
`%LOCALAPPDATA%\Programs\Mjolnir\bin` for the current user, adding it to the
user `Path` unless `MJOLNIR_NO_MODIFY_PATH` is set. `MJOLNIR_INSTALL_DIR` and
`MJOLNIR_VERSION` work as they do for `install.sh`. Re-running it replaces the
installed files, including a running `mj.exe`.

The bundle carries the Linux session workers for container and SSH targets
and `mj-worker.exe` for local bare sessions on the Windows controller. A local
bare session can run in the selected checkout or in a managed clone under
`.mj\clones\<session id>`; the managed clone leaves the selected checkout
untouched. A Windows host reached over SSH is not a local bare session and
still runs only in the selected checkout. The built-in `podman` target works
with a Podman machine, for example from Podman Desktop; see
[Native Windows](/podman/#native-windows). The built-in `docker` target works
with Docker Desktop's Linux engine; see
[Native Windows](/docker/#native-windows).

## Homebrew

```sh
brew tap brokkai/tap
brew trust brokkai/tap
brew install --formula brokkai/tap/mjolnir
```

Name the formula in full. A bare `brew install mjolnir` installs an unrelated, deprecated Homebrew cask of the same name instead of `mj`. Recent Homebrew versions refuse to load formulae from a tap until you trust it; that is what `brew trust` does. The formula installs the same release bundle into Homebrew's `libexec` and puts only `mj` on `PATH`.

## Keeping Mjolnir current

On every interactive startup, before starting the daemon, `mj` asks the channel it was installed from whether a newer release exists. If one does, mj says what it found and asks `Upgrade now? [Y/n]` before changing anything. Answering `y` runs the upgrade for your install method and restarts mj into the new version:

- Release installer installs on Linux, macOS, and Windows download the release archive, verify its SHA-256 sidecar, update the CLI and bundled helper binaries, and restart mj.
- npm installs: mj runs `npm install -g @brokkai/mjolnir@latest` so npm keeps ownership of `node_modules`. `npx` runs are ephemeral, so mj only prints the command.
- Homebrew installs: mj runs `brew update` (so the local formula index learns about the release) and then `brew upgrade --formula brokkai/tap/mjolnir` (the bare name `mjolnir` is an unrelated Homebrew cask).

An `mj` from a Rust release (v3.1.0 or older) reaches the Go build through this same check; see [Moving from a Rust release](#moving-from-a-rust-release). A newer release that lacks the archive for your platform is reported as a failed update check, and `mj` starts as it is.

When `mj` finds the daemon running a different build, it replaces the daemon only if its own build is newer: a later release or, within one release, a build from a later commit, or of the same commit, the one whose executable was installed last. An older `mj`, such as a stale copy earlier on `PATH`, uses the newer daemon and says so. When `mj` cannot tell which build is newer, it also keeps the running daemon and says so; `mj daemon restart` then replaces it.

The check contacts the channel's own endpoint — GitHub Releases, the npm registry, or the Homebrew tap on GitHub — and it is skipped entirely for non-interactive commands, development builds, or when `MJOLNIR_NO_UPDATE_CHECK` is set. Set that variable to disable automatic update checks altogether.

`mj update` runs the same upgrade without asking, for a script or another program: it installs the newer release for your install method and exits, without restarting anything. The next `mj` command that connects replaces the running daemon. On an `npx` run it prints the command to run, and on a development build it changes nothing. `mj update --to <version>` installs that release instead of the latest, and changes nothing when `mj` is already that release or a later one; Homebrew installs only its newest release, so there it prints the command when that is another one. `mj update --json` prints one JSON object instead of a sentence: `outcome` (`up_to_date`, `updated`, `manual` or `development_build`), `current`, and, when there is a newer release, `latest` and for `manual` the `command`. The [desktop app](/desktop/#updates) runs `mj update --to` with its own version when it starts, so an `mj` that is used through the app moves when you update the app, and not before. Because you ask for it by name, `mj update` runs even when `MJOLNIR_NO_UPDATE_CHECK` is set.

## npm or npx

The npm package requires Node.js 18 or newer and supports macOS and glibc-based Linux on x86_64 and ARM64. A WSL2 Linux environment is supported when it meets those requirements.

Install it globally:

```sh
npm install -g @brokkai/mjolnir
```

Or run it without a global installation:

```sh
npx -y @brokkai/mjolnir
```

The package includes the native bundle for the selected platform; it does not download a binary on first launch. Native Windows is not an npm target.

## Build from source

Mjolnir is written in Go. Building it needs Git, Python 3 and Go; `go/go.mod` names the Go version, and an older Go downloads that toolchain by itself. Clone the repository and build `mj` and the session worker for this machine:

```sh
git clone https://github.com/BrokkAi/mjolnir.git
cd mjolnir
go/scripts/build.sh
go/bin/mj --version
```

Use the script rather than a plain `go build`: it stamps the build's identity into both programs, and `mj` refuses a worker without that stamp. The result in `go/bin` is a development build. It refuses to start, replace, stop or migrate the daemon and store of your installed Mjolnir, so give it an instance of its own:

```sh
go/bin/mj --instance dev
```

`go/bin/mj-worker` runs local bare sessions. Container and remote targets need a Linux worker for the target's architecture beside `mj`, named `mj-worker-<target-triple>`. The Go module is pure Go, so it cross-compiles from any host:

```sh
GOOS=linux GOARCH=arm64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT=go/bin/linux-arm64 go/scripts/build.sh
cp go/bin/linux-arm64/mj-worker go/bin/mj-worker-aarch64-unknown-linux-musl
```

For x86_64 targets use `GOARCH=amd64` and the name `mj-worker-x86_64-unknown-linux-musl`. The [configuration reference](/configuration/#process-and-path-overrides) covers the worker path and verified-download overrides.

The dictation helper is a separate module and the one part that needs a C compiler:

```sh
go -C go/voice-worker build -o ../bin/mj-voice-worker .
```

It loads the system's audio library at run time, so no audio development headers are needed to build it.

Release archives are built by `go/scripts/package-release.sh`, which packages the programs above for the operating system it runs on.

## Verify the installation

```sh
mj --version
mj doctor
```

`mj doctor` checks the controller, configuration, harness credentials, targets, and required workers. Resolve reported errors before launching a session; the [troubleshooting guide](/troubleshooting/) explains the common failures.

## First run

Mjolnir runs a coding agent and can install its own pinned copy when you sign
in. Choose **Set up a managed agent** on the welcome screen or in Settings →
Agent Profiles; Mjolnir creates the profile and opens sign-in. If you already
have an agent installed and signed in, **Detect profiles** finds it. DSH and
MiniMax Code have no sign-in in Mjolnir, so each needs its API key, either
`DEEPSEEK_API_KEY` or `MINIMAX_API_KEY`. Export it before you start `mj`, or leave
it unset and managed setup asks for the key and saves it to `secrets.toml` beside
`config.toml`. The desktop app and Web UI offer the same Agent Profiles setup and
sign-in in Settings. Then go to a project directory and run `mj`:

```sh
cd path/to/your/repository
mj
```

The first interactive `mj` automatically discovers installed agents, login-free API keys exported to it, and the current GitHub repository, and every later plain `mj` launch adds profiles for newly installed agents; `mj go`, `mj workspaces`, and the relaunch after an upgrade do not. A brief welcome reports prerequisite errors, and container images download in the background. Use **Detect profiles** in Settings to rerun agent discovery. `mj go` is a shortcut for later: it remembers each folder's setup and returns to that folder's last conversation. The [quickstart](/quickstart/) walks through the first session. For unattended or advanced setup, see [configuration](/configuration/), [profiles](/profiles/), [targets](/targets/), and the complete [CLI reference](/cli-reference/).

## Uninstall

Stop your sessions and the daemon first; `mj daemon stop` alone leaves session workers running. The [quickstart](/quickstart/#stopping-and-uninstalling) lists what each way of stopping leaves running and which files and directories to remove.
