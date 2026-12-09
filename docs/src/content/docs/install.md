---
title: Install Mjolnir
description: Install the Mjolnir 2 controller and its bundled workers on Linux, macOS, WSL2, or native Windows.
---

Mjolnir's controller runs on Linux and macOS. On Windows, use a Linux distribution under WSL2; a native Windows build is also published as a preview (see [Native Windows](#native-windows-preview)).

The release installer is the simplest route. The npm package installs the same native release bundle. Cargo and source builds are useful when you want only the headless controller or are developing Mjolnir itself, but they do not automatically install the portable Linux workers required by managed and remote targets.

## Release installer

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | bash
```

The installer selects the release for the current Linux or macOS architecture, verifies the downloaded artifacts against their published checksum sidecars (a release without them is refused), and installs them in `~/.local/bin` by default. A release bundle contains:

- `mj`, the terminal controller and CLI
- `mj-voice-worker`, used for local dictation
- static x86_64 and ARM64 Linux session workers for remote and container targets
- on macOS, a native `mj-worker` for local bare sessions

The Linux controller requires glibc 2.28 or newer; only the portable workers
are static musl binaries. Alpine is not a controller release target.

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

## The Go build (Linux)

Mjolnir also has a Go build: the same `mj`, daemon and workers, written in Go, reading the same configuration and store and speaking the same protocols, so either build can take over from the other. Releases publish it for Linux on x86_64 and ARM64 as `brokk-mjolnir-go-<tag>-linux-amd64.tar.gz` and `brokk-mjolnir-go-<tag>-linux-arm64.tar.gz`, beside the Rust archives. Install it with the release installer:

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_IMPLEMENTATION=go bash
```

Without `MJOLNIR_VERSION`, the installer takes the newest release that carries the Go build. The bundle has the same files as the Rust one: `mj`, `mj-voice-worker`, and the static Linux and macOS session workers. A Go install's update check follows the Go build: it offers the next release's Go archive, never a Rust one. A release ships the Go build only when it passed its release checks; until a release carries it again, a Go install keeps its version.

To move an existing Rust release install to the Go build, set **Settings → Advanced → Implementation** to `go` (`advanced.implementation` in `config.toml`). Settings offers it only on Linux x86_64 and ARM64, where both builds are published; on other platforms it appears only if the file already sets it, so you can clear it. The next time `mj` starts in a terminal, it installs the Go build of the newest release in place of the running one, without asking, and restarts into it. Both builds of a release share a version and commit, so the build installed last is the newer one: it replaces the running daemon, sessions keep running, and each session's worker moves to the new build once the session is idle. Leaving the setting unset keeps whichever build is installed, including one you installed with `MJOLNIR_IMPLEMENTATION`.

**The move is one way.** The Go build upgrades the store when its daemon first opens it, and the Rust build cannot open that store afterwards. A Go install therefore does not offer the choice, and if `config.toml` still asks for `rust` it stays on the Go build and says so. A Rust `mj` that meets the store afterwards, whether left open in another terminal or installed again on top, refuses it (`Mjolnir database schema 189 requires at least build schema 189 ...; this build supports 188`) and exits; the Go daemon and its sessions keep running. Back up the data directory first if you may want to return to the Rust build.

A switch never installs an older release, and it needs a release that carries the build you asked for. When it cannot happen, the dashboard says why and keeps the running build, for example when `config.toml` asks for the Go build on macOS, or for an npm or Homebrew install, whose package managers own their files: install the Go build with the release installer instead. In daemon-container mode (`daemon.runtime = "podman"` or `"docker"`) the daemon still runs the release's container image, which is the Rust build.

## Native Windows (preview)

Every release also publishes `brokk-mjolnir-<tag>-x86_64-pc-windows-msvc.zip`,
with `mj.exe` and the same static x86_64 and ARM64 Linux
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

The preview bundle carries only Linux session workers, so sessions run on
container or SSH targets. Local bare sessions are unavailable. Containers
through Docker Desktop's Linux engine have not been verified end to end yet.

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
- Cargo installs: mj prints `cargo install --locked brokk-mjolnir` and leaves the rebuild to you.

The check follows the build that is installed: a Rust install upgrades to the next Rust build and a Go install to the next Go build, unless Settings ask to switch (see [The Go build](#the-go-build-linux)).

When `mj` finds the daemon running a different build, it replaces the daemon only if its own build is newer: a later release or, within one release, a build from a later commit, or of the same commit, the one whose executable was installed last. An older `mj`, such as a stale copy earlier on `PATH`, uses the newer daemon and says so. When `mj` cannot tell which build is newer, it also keeps the running daemon and says so; `mj daemon restart` then replaces it.

The check contacts the channel's own endpoint — GitHub Releases, the npm registry, or the Homebrew tap on GitHub — and it is skipped entirely for non-interactive commands, debug builds, or when `MJOLNIR_NO_UPDATE_CHECK` is set. Set that variable to disable automatic update checks altogether.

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

## Cargo

Mjolnir requires Rust 1.99 or newer. Install the headless controller from crates.io with:

```sh
cargo install --locked brokk-mjolnir
```

This installs only `mj`. Install `brokk-mj-worker` beside it to run a bare runtime on this machine; on macOS that worker is native. Container and remote targets need a target-compatible static Linux worker: install an architecture-named worker beside `mj`, point `MJ_WORKER_DIR` or `MJ_WORKER_BINARY` at one, or configure the verified `MJ_WORKER_URL` and `MJ_WORKER_SHA256` fallback. The release installer and npm package supply both supported portable worker architectures automatically, so use one of those complete bundles unless you intend to build and manage workers yourself.

```sh
cargo install --locked brokk-mjolnir brokk-mj-worker
```

Add the local dictation sidecar when voice input is wanted:

```sh
cargo install --locked brokk-mjolnir brokk-mj-voice-worker
```

Cargo places the executables in its configured binary directory, normally `~/.cargo/bin`. Ensure that directory is on `PATH`.

## Build from source

Clone the repository, enter it, and build the native headless controller for development:

```sh
git clone https://github.com/BrokkAi/mjolnir.git
cd mjolnir
cargo build --release -p brokk-mjolnir
./target/release/mj --version
```

The development wrapper builds the correct pair for the host:

```sh
scripts/run.sh --release -- --version
```

On Linux this builds the controller natively and cross-compiles only
`brokk-mj-worker` for the matching musl target. On macOS both binaries are
native, enabling a local bare runtime without a Linux cross toolchain. Managed Linux
targets from macOS still need a packaged worker or an explicit override.

To install `mj` from a checkout together with the worker that container and remote targets need, run:

```sh
scripts/install.sh
```

The script builds the static Linux worker for the host architecture, builds `mj` and the dictation helper with the same `cargo build` invocations as `scripts/run.sh` so the two scripts share build caches, and places the worker beside the installed `mj` as `mj-worker-<target-triple>`. It builds the release profile unless you pass another, for example `scripts/install.sh --profile dev`. On macOS it also installs the native worker for a local bare runtime and builds the Linux worker through Docker or Podman when one is running. It installs into `~/.cargo/bin` unless `CARGO_INSTALL_ROOT` or `CARGO_HOME` names another root. Targets on another architecture still need the release installer or a manually built worker.

To build a portable worker manually, use:

```sh
rustup target add x86_64-unknown-linux-musl
cargo build --release --target x86_64-unknown-linux-musl \
  -p brokk-mj-worker --bin mj-worker
```

On ARM64 Linux, substitute `aarch64-unknown-linux-musl`. Place a worker for
another target architecture beside the controller as `mj-worker-<target-triple>`,
for example `mj-worker-aarch64-unknown-linux-musl`. The [configuration
reference](/configuration/#process-and-path-overrides) covers the worker path
and verified-download overrides.

To work only on controller commands without launching sessions, use:

```sh
cargo run -p brokk-mjolnir -- --instance docs-dev --help
```

Building the optional voice worker on Linux requires ALSA development headers.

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
have an agent installed and signed in, **Detect profiles** finds it. DSH needs no
sign-in in Mjolnir: it uses the API key saved in DSH, or `DEEPSEEK_API_KEY`
exported before starting `mj`, and discovery offers it. Then go to a project directory and run `mj`:

```sh
cd path/to/your/repository
mj
```

The first interactive `mj` automatically discovers installed agents, login-free API keys exported to it, and the current GitHub repository, and every later plain `mj` launch adds profiles for newly installed agents; `mj go`, `mj workspaces`, and the relaunch after an upgrade do not. A brief welcome reports prerequisite errors, and container images download in the background. Use **Detect profiles** in Settings to rerun agent discovery. `mj go` is a shortcut for later: it remembers each folder's setup and returns to that folder's last conversation. The [quickstart](/quickstart/) walks through the first session. For unattended or advanced setup, see [configuration](/configuration/), [profiles](/profiles/), [targets](/targets/), and the complete [CLI reference](/cli-reference/).

## Uninstall

Stop your sessions and the daemon first; `mj daemon stop` alone leaves session workers running. The [quickstart](/quickstart/#stopping-and-uninstalling) lists what each way of stopping leaves running and which files and directories to remove.
