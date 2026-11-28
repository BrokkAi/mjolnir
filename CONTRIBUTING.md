# Contributing to Mjolnir

Thanks for helping improve Mjolnir. Contributions from people using AI tools
are welcome; everyone remains responsible for the accuracy, safety, licensing,
and relevance of what they submit. Please follow the
[Code of Conduct](CODE_OF_CONDUCT.md).

## Before You Start

- Search existing issues and pull requests before opening a new one.
- Use the TUI, session, or remote bug form for incorrect behavior while Mjolnir
  is running. Use the other-bug form for installation, development setup,
  packaging, updating, or documentation problems. Blank issues remain
  available when neither form fits.
- Keep changes focused on one problem or capability. For a large target,
  session-format, execution-policy, checkpoint, worker-protocol, or release
  change, open an issue or discuss the direction on
  [Discord](https://discord.gg/geYkWUeH) first.
- Do not put credentials, private source code, or unredacted private
  transcripts in issues, tests, logs, or pull requests. Report suspected
  vulnerabilities privately to
  [feedback@brokk.ai](mailto:feedback@brokk.ai).

An issue is useful but not mandatory for a well-scoped pull request. Use
`Fixes #123` or `Closes #123` when a pull request resolves an existing issue.

## Development Setup

Mjolnir is a Rust 2024 workspace using the compiler pinned in
`rust-toolchain.toml` (also declared in `Cargo.toml`). The default members build the headless `mj`
controller and its terminal dashboard. `voice-worker` is a workspace member
but not a default member, so this build does not include it:

```bash
cargo build --release
./target/release/mj --instance dev
```

Use `scripts/run.sh` when exercising sessions: on Linux it builds the native
controller plus the dedicated musl worker, while macOS builds both binaries
natively for local bare-runtime development.

`scripts/install.sh` installs the same binaries from the checkout into Cargo's
install root, so managed targets find the portable worker beside `mj`. Both
scripts build through `scripts/lib/build.sh` and default to the release profile,
so they share Cargo artifacts and neither forces the other to recompile. The
default is release because the worker these scripts build is uploaded to remote
and container targets, where an unoptimized binary costs transfer size and
session speed. A profile flag applies to every binary a script builds, so pass
`--profile dev` to both, or to neither, when trading that for link speed.

Container sessions use `ghcr.io/brokkai/mjolnir/session-base:latest` by default. That image is Mjolnir's Ubuntu 24.04-based default session image, with pinned Node.js and agent harnesses preinstalled.
Use `mj image build` to build a per-bundle image from the project's mise recipe.
Development builds prefer the portable worker built from your checkout. Its
build identity covers committed inputs only, so a published worker that reports
the same build can still lack your uncommitted changes.

Daemon-container mode uses `ghcr.io/brokkai/mjolnir/daemon:latest` in development
builds and the matching version tag in releases. To test daemon-container mode
from your checkout, run `scripts/build-daemon-image.sh podman` and set
`[daemon] image` to `localhost/mjolnir/daemon:dev`.

Native Windows builds the controller only. Windows runs no worker, so it has no
`localhost` target; its sessions run on Linux, in Docker Desktop's Linux engine
or on an SSH host. Install Visual Studio Build Tools with the C++ workload. On
ARM64 Windows, also add the ARM64 build tools and the C++ Clang compiler
component, and put its `VC\Tools\Llvm\ARM64\bin` on `PATH`: `ring` and
`aws-lc-sys` compile their ARM64 assembly with clang. Container and SSH targets
need the static Linux worker built from the same package version and worker
inputs as `mj.exe`. The controller and worker may come from different commits
when those commits changed only controller code or documentation. Build the
worker on Linux or WSL with
`cargo build -p brokk-mj-worker --target <arch>-unknown-linux-musl`, then point
`MJ_WORKER_DIR` at a directory holding it as
`mj-worker-<arch>-unknown-linux-musl`, or `MJ_WORKER_BINARY` at the file.

Use a separate named instance for every development daemon, CLI, and UI run;
do not point a test build at your live default instance. Explicit `MJ_CONFIG_DIR`
and `MJ_DATA_DIR` override instance paths, so keep test overrides isolated too.

Bare `mj` opens the workspace dashboard; a fresh instance shows the welcome
dialog and creates its first workspace from the current directory name. The `brokk-mj-voice-worker` workspace member provides local
`prefix+m` dictation (`ctrl+b`, then `m`, by default).
On Debian or Ubuntu, install the ALSA development headers before building it:

```bash
sudo apt-get install libasound2-dev
cargo build --release -p brokk-mj-voice-worker
```

The worker is optional for ordinary Mjolnir development. When testing
dictation, put `mj-voice-worker` beside `mj` in the target directory or set
`MJ_VOICE_WORKER` to the worker executable.

## Crate Layout

The control plane starts with a foundation and then splits into independent
branches. A crate may use the crates below it. It must never use a crate above
it or introduce a dependency between sibling branches.

- `brokk-mj-core` (`mj-core/`, library `mj_core`) is the foundation. It holds
  configuration, persisted-state types, the relay protocol, and the
  shared transcript, diff, and target types.
- `brokk-mj-harness-install` (`mj-harness-install/`, library `mj_harness_install`)
  owns managed harness installation, executable discovery, login environment
  probing, and session image recipes. Core owns shared harness pins.
- `brokk-mj-review`, `brokk-mj-checkpoint`, and `brokk-mj-transcript` live in
  their matching directories. They build on core and share review logic,
  archive handling, and transcript projection across the runtime branches.
- `brokk-mj-build-id` (`mj-build-id/`, library `mj_build_id`) holds the build
  identity: the commit, its time and the worker input digest, read by its build
  script. Only the two programs depend on it, and they install it at startup
  (`mj_core::worker_build::install`). It is rebuilt after every commit, so no
  library may depend on it: that would make a commit recompile the library
  and everything above it.
- `brokk-mj-microvm` (`mj-microvm/`, library `mj_microvm`) provides the Linux
  Nitro Sandbox host engine and its guest agent.
- `brokk-mj-worker-mcp` (`mj-worker-mcp/`, library `mj_worker_mcp`) serves the
  worker's project memory, delegation, and review MCP tools.
- `brokk-mj-worker-review` (`mj-worker-review/`, library `mj_worker_review`)
  captures review state in Git repositories and installs the pre-push hook.
- `brokk-mj-worker-runtime` (`mj-worker/`, library `mj_worker`) is the target
  side. It runs locally, in a container, or on an SSH/EC2 host and owns the
  harness, durable command queue, and relay journal.
- `brokk-mj-worker` (`mj-worker-bin/`) is the `mj-worker` program: argument
  parsing and the entry point over the runtime library. It is its own package
  so that what only the program needs, its build stamp, is not a dependency
  of the library that other crates' tests use.
- `brokk-mj-client` (`mj-client/`, library `mj_client`) holds client-facing
  contracts and shared presentation helpers. It uses the foundation.
- `brokk-mj-targets` (`mj-targets/`, library `mj_targets`) is where a
  session's worker runs (a local directory, a container, an SSH host, an EC2
  instance) and the commands that provision, control and clean it up. It uses
  the foundation and knows nothing of the store or of
  session lifecycle. `mj_controller` re-exports its modules under their old
  names.
- `brokk-mj-session-types` (`mj-session-types/`, library `mj_session_types`)
  holds types that two crates which must not depend on each other both name:
  today the plan for recovering a worker, which staging fills in and the
  session runtime follows, and the harness preparation failure. Add a type
  here for that reason only, and keep behaviour out of it.
- `brokk-mj-store` (`mj-store/`, library `mj_store`) is the daemon's
  database: the SQLite schema and migrations, the session, environment and
  event records, the single writer, and the gates that order recovery and
  worker lifecycle against it. It builds on the targets crate.
  `mj_controller` re-exports its modules under their old names.
- `brokk-mj-accounts` (`mj-accounts/`, library `mj_accounts`) covers harness
  profiles' accounts: whether a profile is logged in, the login terminal, and
  each provider's quota and usage reader with the scheduling and health built
  on them. It builds on the targets and store crates. `mj_controller`
  re-exports its modules under their old names.
- `brokk-mj-import` (`mj-import/`, library `mj_import`) brings work into
  Mjolnir and carries it between sessions: importing another tool's sessions,
  the project catalog, transcript compaction with the utility model, and
  handoff. It builds on the targets, store and accounts crates.
  `mj_controller` re-exports its modules under their old names.
- `brokk-mj-sessionwiki` (`mj-sessionwiki/`, library `mj_sessionwiki`) is the
  index of session history that searches, the resume picker and workers'
  history queries read: keeping it in sync and answering queries over it. It
  builds on the targets, store and import crates. `mj_controller` re-exports
  its module under its old name.
- `brokk-mj-build-cache` (`mj-build-cache/`, library `mj_build_cache`) is the
  caches Mjolnir keeps on a session's host: the mbx compiler cache and its
  installation, the shared clone cache, and the native build-tool caches. It
  builds on the targets and store crates. `mj_controller::controller`
  re-exports its modules under their old names.
- `brokk-mj-worker-staging` (`mj-worker-staging/`, library
  `mj_worker_staging`) puts what a session needs onto its target and keeps it
  current: selecting, verifying and installing the worker binary, installing
  the harness, transferring the profile, and the commands that probe, stop
  and restart a staged worker. It fills in the plans of the session types
  crate and builds on the targets, store and accounts crates.
  The methods on `Controller` that orchestrate it stay in the controller.
- `brokk-mj-session-runtime` (`mj-session-runtime/`, library
  `mj_session_runtime`) is the daemon's side of a running session: the
  session manager's relay actors, the relay client and credential sync,
  worker recovery, checkpoint transfer, and GitHub credentials. It builds on
  worker staging and worker launch. `mj_controller` re-exports its modules
  under their old names.
- `brokk-mj-review-host` (`mj-review-host/`, library `mj_review_host`) is
  where turn review runs: the host that feeds the review driver, its state,
  and the environment trait it reviews through. It builds on the session
  runtime and the store and does not depend on the controller. The daemon
  supplies the production environment in `mj-daemon/src/review_host/`.
- `brokk-mj-worker-launch` (`mj-worker-launch/`, library `mj_worker_launch`)
  plans what a session's worker is launched with, as functions over the
  configuration and the session records: launch configuration, staged files,
  the recovery plan and the reconnect command. `Controller`'s methods of the
  same names call it, and so does the session runtime's worker recovery.
- `brokk-mj-profile-catalog` (`mj-profile-catalog/`, library
  `mj_profile_catalog`) discovers what each profile's harness offers (models
  and options), caches the answers and keeps them current. It builds on
  worker staging and is a sibling of the session runtime.
- `brokk-mj-github-relevance` (`mj-github-relevance/`, library
  `mj_github_relevance`) is the on-device classifier that decides which GitHub
  events matter to a session, with the download of its weights and runtime.
  The GitHub watcher calls it to classify items for each session.
- `brokk-mj-github-watch` (`mj-github-watch/`, library `mj_github_watch`) polls
  GitHub, classifies items, and records progress and mailbox events in the
  store. The daemon supplies live configuration, credentials, and public notices.
- `brokk-mj-controller` (`mj-controller/`, library `mj_controller`) is the
  daemon side below the daemon process itself. It owns the database,
  provisions targets, and manages sessions. It uses the foundation and client
  branches.
- `brokk-mj-setup` (`mj-setup/`, library `mj_setup`) is what Mjolnir finds on
  a machine and what it can say is wrong with it: first-run discovery
  (`setup`) and the doctor's checks (`doctor`). It sits above the controller,
  which it inspects and which does not use it.
- `brokk-mj-server` (`mj-server/`, library `mj_server`) is the daemon's HTTP
  API and web viewer server: routes, request and response types,
  authentication, image build endpoints, and the embedded viewer assets. It
  uses the shared store, target, and session crates. The daemon implements
  its backend traits over live state.
- `brokk-mj-daemon` (`mj-daemon/`, library `mj_daemon`) is the daemon process
  (`mj daemon-run`): its runtime state, the implementation of the HTTP API
  over that state, and the daemon-owned services and pollers. It builds on the
  controller and the server and re-exports the server as `mj_daemon::server`.
  It is a separate crate so an edit to the daemon does not recompile the
  controller or the server.
- `brokk-mj-chat` (`mj-chat/`, library `mj_chat`) holds the conversation view
  state that the terminal and web surfaces render. It uses the foundation and
  client branches, in parallel with the controller.

Production dependencies keep the controller and worker independent; tests may
use the other crate as a dev-dependency. The controller and chat branches must not depend on each other;
anything they both need belongs in the foundation or client crate. The worker
and controller still talk over the relay protocol. Keeping these branches
apart lets Cargo compile them at the same time, and it stops an edit in one
from rebuilding the other.

`brokk-mj-tui` (`mj-tui/`) builds on the client and chat branches;
`brokk-mjolnir` (`mj-cli/`, which builds the `mj` binary) joins the controller,
chat, and TUI branches. Put new code in the lowest crate that can hold it.

## Understand the Runtime Boundaries

Mjolnir is a session control plane: a persistent per-user daemon owns the
session store, and the terminal dashboard, the web viewer, and the one-shot
CLI commands are all clients of it. The detailed repository contracts are
maintained in [AGENTS.md](AGENTS.md). The most important contribution
boundaries are:

- Do not write logs to standard error while a surface owns the terminal.
  Controller-facing processes log through the non-blocking rotating file
  logger (`mj-cli/src/logging.rs`) under the Mjolnir data directory, which
  retains ten files; never block or corrupt a surface that owns the terminal.
- Detaching a client must never tear down sessions. The daemon and detached
  workers keep running when the dashboard or viewer exits, and quitting a
  surface must stay responsive while its cleanup stays bounded.
- Permission requests must preserve the complete requested content. Long
  commands, descriptions, and option labels must remain reachable while
  wrapping, scrolling, paging, and resizing.
- Terminal ownership and restoration must be deterministic across normal exit,
  cancellation, signals, panics, subprocess failures, and startup errors.
- Keep relay-protocol compatibility and the separation between
  controller-owned and worker-owned state. Cancellation, permissions, and
  transcript behavior must remain deterministic across that boundary.
- The terminal dashboard and the web viewer render the same `mj-chat`
  conversation state. Preserve machine-readable daemon output and shutdown
  semantics when changing shared code.
- Configuration and session provenance are versioned persisted formats. Make
  migrations, fallback behavior, and workspace ownership explicit rather than
  silently reinterpreting stored state.
- Do not add lint suppressions to make CI pass. Fix the underlying problem; if
  an external constraint genuinely requires an exception, document the
  invariant that makes it safe.

## Tests and Documentation

Add the smallest regression test that would have caught the problem:

- Put focused unit tests beside the implementation in its module-level
  `#[cfg(test)]` block.
- For state-machine changes, test the event transition or input handler
  directly instead of relying only on a manual TUI check.
- Use the integration tests in `mj-cli/tests/` — `termination_pty.rs` for
  terminal restoration and signal behavior, plus the import, logging,
  store-divergence, daemon-startup, instance, and ACP tests beside it.
- Use the deterministic shell/expect harness in `tests/e2e/` for flows that
  need a process boundary — for example
  `tests/e2e/run-reliability.sh --scenario multi-client-happy-path --seed N <mj binary>`
  for multi-client daemon/dashboard reliability, `session_restart_chaos.sh`,
  and the Playwright web checks under `tests/e2e/web/`. There, `npm ci && npm
  test` runs the unit tests and the self-contained `deterministic` Playwright
  project, which needs no daemon; the `lab` project holds the live TUI/browser
  convergence case and runs only through
  `tests/e2e/run-browser-reliability.sh --seed N <mj binary>`.
- Add negative controls for permission, protocol, persistence, cleanup, and
  terminal-lifecycle changes.
- Update the embedded guides in `mj-targets/docs/`, `docs/SSH.md`,
  `docs/AWS.md`, and the pages in `docs/src/content/docs/` when a user-visible
  command, keyboard action, setup flow, harness, target kind, configuration
  option, or limitation changes; `docs/scripts/sync-podman.mjs` copies the
  four runtime guides into the site during the dev, check, and build hooks.
  See [docs/README.md](docs/README.md) for source ownership and link checks.
  Update [README.md](README.md) when the front-door positioning,
  installation, compatibility, or primary quick start changes.
- Update [AGENTS.md](AGENTS.md) when an implementation invariant or contributor
  checklist changes.

During development, run targeted tests by name or module. Run Cargo tests
outside restricted sandboxes: the suite requires loopback TCP and Unix sockets.
For Rust code or Cargo dependency changes, run the core checks before submitting:

```bash
cargo fmt --check
cargo clippy --all-targets -- -D warnings
cargo build --release
cargo test
```

Documentation-only changes need diff review and the applicable documentation
checks, not a full Rust build. For website changes, run `npm run check`,
`npm run build`, and `PUBLIC_DOCS_BASE=/mjolnir npm run build` in `docs/`.

Cargo never deletes stale build output, and each distinct feature or flag set
keeps its own incremental cache, so `target/` grows without bound (one checkout
reached 144 GiB). Run `scripts/sweep-target.sh` now and then, or before a long
validation run; it removes artifacts no build has used in 7 days and needs
`cargo install cargo-sweep --locked`.

When changing the voice worker, also run:

```bash
cargo clippy -p brokk-mj-voice-worker --all-targets -- -D warnings
cargo test -p brokk-mj-voice-worker
cargo build --release -p brokk-mj-voice-worker
```

UI changes need proportionate manual validation in every affected surface.
Check the terminal dashboard and the web viewer separately; for layout changes,
include narrow and resized terminals. Also exercise the viewer when shared
rendering, session, review, or permission code affects those paths.
Include a screenshot or terminal recording for visible rendering changes.

CI runs workspace lint, the workspace tests in parallel shards, and portable Linux musl worker checks in independent jobs. Check-ins run on Linux only. The macOS lane (`.github/workflows/macos.yml`) runs the workspace
tests and the voice worker on macOS. The Windows
lane (`.github/workflows/windows.yml`) compiles the workspace tests, runs the
controller-side suites and the installer test on Windows. Both lanes run nightly and on manual dispatch
(`.github/workflows/nightly.yml`) and for every release tag; check-ins do not
run them. A failing nightly lane opens or reopens its
own tracking issue, and that lane's next passing run closes it. Separate jobs check formatting, older GNU/Linux
compatibility, a deterministic multi-client reliability scenario,
the Linux voice worker, dependency licenses, and packaged legal files.
Build caches are isolated by job, OS, architecture, and configuration, with
per-commit keys that restore compatible prior builds and refresh after success.
The lint and test jobs cache compiled third-party dependencies only, saved from master even when tests fail.
A newer commit cancels a pull request's superseded run; every commit pushed to master runs to completion. You do not need to reproduce
every runner locally, but consider terminal capabilities, path syntax,
filesystem behavior, subprocesses, audio dependencies, and platform-specific
packaging when changing portable code.

## Dependency and License Changes

Commit `Cargo.lock` when dependency resolution changes. Mjolnir uses a reviewed,
deny-by-default dependency-license policy and ships generated notices for the
Rust workspace, native voice dependencies, and embedded fonts. Do not broaden
an allowed license or add an exception without explaining
and reviewing the obligation it introduces.

CI checks the dependency-license policy using pinned cargo-deny. Generated
third-party reports are release artifacts, not repository files: the tag
workflow creates them with cargo-about and the audited native/font inventory.
Do not regenerate or commit reports when bumping a version.

To check a dependency or license-policy change locally:

```bash
cargo install --locked cargo-deny --version 0.20.2
cargo fetch --locked
cargo deny --workspace --config licenses/deny.toml --locked check licenses
```

Keep the audited license inputs under `licenses/` current when changing bundled
native material or fonts. Cargo includes the root LICENSE via workspace
metadata; there are no per-crate copies to synchronize. CI checks actual crate
contents, and release packaging fails if notice generation fails.

## Pull Requests

A useful pull request description lets a reviewer understand the behavioral
change without reconstructing it from the file diff. Recent Mjolnir pull
requests consistently provide:

- A concise description of what changed, why, and the observable effect.
- Key semantic changes rather than a list of edited files.
- Root cause for bug fixes when it is known.
- Before/after evidence and capability or safety boundaries for UI, session,
  target, execution-policy, checkpoint, terminal, remote, or voice changes.
- Important touch points for broad or cross-cutting changes.
- Exact test, lint, build, packaging, benchmark, and manual-validation commands
  actually run.

If a relevant check could not be run or failed because of an environment
constraint, say so explicitly and include any narrower validation that did
pass. Do not report a check as passing based only on an expected outcome.

Reviewers will pay particular attention to:

- Terminal ownership, restoration, dashboard and viewer resilience, and
  complete permission content.
- Relay-protocol compatibility and correct separation between
  controller-owned and worker-owned state.
- Cancellation, deterministic transcript and tool-result behavior, and
  checkpoint and recovery correctness.
- Safe permission, worktree, session, configuration, and remote-control
  boundaries.
- Regression tests, negative controls, and manual evidence for affected modes.
- Documentation and repository-contract drift.
- Cross-platform behavior, release packaging, and dependency-license
  obligations.

## Releases

Releases are maintainer-driven. Do not bump crate versions in a pull request.
The tagging runbook lives in [RELEASING.md](RELEASING.md).
