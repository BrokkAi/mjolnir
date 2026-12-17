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

Mjolnir is written in Go. The source is the module under `go/`, built with the
Go version `go/go.mod` names. Build the two programs, `mj` (the client, the
daemon and the terminal dashboard) and `mj-worker` (the process beside each
session's agent), and run them from the checkout:

```bash
go/scripts/build.sh
go/bin/mj --instance dev
```

`go/scripts/build.sh` needs Git and Python 3 besides Go: it stamps the build
identity (the commit, its time and a digest of the worker's sources) into the
binaries, and a worker without that stamp refuses to run. It builds without
optimization by default, which is the fast build for an edit loop;
`MJ_GO_OPTIMIZE=1` builds optimized. Use `go/scripts/go-dev` for `go test`,
`go vet` and compile checks; it runs Go from `go/` with the same fast
settings, so package paths are relative to `go/`.

`go/bin` is marked as a development build directory, and an `mj` run from it
refuses to start, replace, stop or migrate the default instance. Use a separate
named instance for every development daemon, CLI, and UI run; do not point a
test build at your live default instance. Explicit `MJ_CONFIG_DIR` and
`MJ_DATA_DIR` override instance paths, so keep test overrides isolated too.

Use `scripts/run.sh -- <mj arguments>` when exercising sessions on container
or SSH targets. It builds `mj`, this machine's worker, the static Linux workers
for x86_64 and arm64 (named `mj-worker-<arch>-unknown-linux-musl`, which is
where `mj` looks for the worker it uploads to a target) and the dictation
helper into `go/bin`, then runs `mj` from there. The main module is pure Go, so
the Linux workers cross-compile on macOS too; no container engine is involved.

`scripts/install.sh` installs the same binaries from the checkout, into
`MJOLNIR_INSTALL_DIR`, else `INSTALL_DIR`, else `~/.local/bin` (where the
release installer puts them). It used to install into Cargo's `bin` directory
(`~/.cargo/bin` unless `CARGO_INSTALL_ROOT` or `CARGO_HOME` says otherwise) and
removes the copies it finds there, so that they do not shadow the new ones on
`PATH`. The installed build is
not a development build: it serves the default instance. Both scripts build
through `scripts/lib/build.sh` and default to an optimized build, because the
worker they build runs every session and is uploaded to remote and container
targets. They share Go's build cache, and a second script started in the same
checkout waits for the first. Set `MJ_GO_OPTIMIZE=0` on either for the fast
unoptimized build.

Container sessions use `ghcr.io/brokkai/mjolnir/session-base:latest` by default. That image is Mjolnir's Ubuntu 24.04-based default session image, with pinned Node.js and agent harnesses preinstalled.
Use `mj image build` to build a per-bundle image from the project's mise recipe.
Development builds prefer the worker built from your checkout. Its
build identity covers committed inputs only, so a published worker that reports
the same build can still lack your uncommitted changes.

Daemon-container mode uses `ghcr.io/brokkai/mjolnir/daemon:latest` in development
builds and the matching version tag in releases. To test daemon-container mode
from your checkout, run `scripts/build-daemon-image.sh podman` and set
`[daemon] image` to `localhost/mjolnir/daemon:dev`.

Native Windows runs the controller only. Windows runs no worker, so it has no
`localhost` target; its sessions run on Linux, in Docker Desktop's Linux engine
or on an SSH host. Build `mj.exe` on Windows with `go/scripts/build.sh` under
Git Bash, or cross-compile it on Linux with `GOOS=windows GOARCH=amd64`.
Container and SSH targets need the static Linux worker built from the same
package version and worker inputs as `mj.exe`. The controller and worker may
come from different commits when those commits changed only controller code or
documentation. Build the worker anywhere with
`GOOS=linux GOARCH=amd64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT=<dir> go/scripts/build.sh`
(or `GOARCH=arm64`), then point `MJ_WORKER_DIR` at a directory holding it as
`mj-worker-<arch>-unknown-linux-musl`, or `MJ_WORKER_BINARY` at the file.

Bare `mj` opens the workspace dashboard; a fresh instance shows the welcome
dialog and creates its first workspace from the current directory name. The
dictation helper, `mj-voice-worker`, provides local `prefix+m` dictation
(`ctrl+b`, then `m`, by default). It is a separate module, `go/voice-worker`,
because it is the one part that needs cgo and a C compiler (it links the malgo
audio library and loads the system's audio library when it runs, so it needs
no audio headers to build):

```bash
go -C go/voice-worker build -o ../bin/mj-voice-worker .
```

The helper is optional for ordinary Mjolnir development. When testing
dictation, put `mj-voice-worker` beside `mj` (the command above puts it in
`go/bin`) or set `MJ_VOICE_WORKER` to the helper executable.

## Package Layout

Everything is one Go module, `go/`, apart from the dictation helper in
`go/voice-worker`. `go/cmd/mj` and `go/cmd/mj-worker` are the two programs;
each is a few lines over a package in `go/internal/`. Most file headers name
the Rust file the code was ported from (`// Port of mj-.../x.rs`); that source
is in the repository's history, not in the tree.

The packages form layers. A package may import the ones below it; Go refuses
an import cycle, and the branches that are siblings below must stay
independent of each other.

- `core` is the foundation: configuration, persisted-state types, the relay
  protocol, harness pins, and the shared transcript, diff and target types.
  `async`, `serdejson`, `logfmt` and `wiretypes` are small helpers beside it.
- `harnessinstall`, `review`, `checkpoint` and `transcript` build on core and
  are shared by the worker side and the daemon side: managed harness
  installation and login environment probing, review logic, archive handling,
  and transcript projection.
- The worker side is `worker` (the target-side runtime: it runs locally, in a
  container or on an SSH or EC2 host and owns the harness, the durable command
  queue and the relay journal), `workermcp` (its project memory, delegation
  and review MCP servers), `workerreview` (review capture in Git and the
  pre-push hook), `microvm` (the Linux Nitro Sandbox host engine and its guest
  agent) and `workerbin` (the `mj-worker` command line). `buildid` holds the
  build identity, which only the two programs install at startup.
- `client` holds the client-facing contracts: the daemon protocol and
  transport, session handles, settings, and shared presentation helpers.
  `chat` is the conversation view state that the terminal and the web surfaces
  render, and `tui` is the terminal dashboard's state and input handling; both
  build on `client` and know nothing of the daemon side.
- The daemon side builds upward from `targets` (where a session's worker runs,
  and the commands that provision, control and clean it up) and `store` (the
  PostgreSQL schema and migrations, the records, the single writer). On those:
  `accounts` (profile logins, quota and usage), `mjimport` (importing other
  tools' sessions, compaction, handoff), `history` (session search, archive and
  native polling over the main store), `buildcache` (the mbx compiler cache, the clone
  cache), `workerstaging` (putting the worker, the harness and the profile on a
  target), `workerlaunch` (what a worker is launched with), `profilecatalog`
  (what each profile's harness offers), `sessiontypes` (types two of these
  must both name), and `sessionruntime` (the daemon's side of a running
  session: relay actors, worker recovery, checkpoint transfer).
- `controller` joins those: it provisions targets and manages sessions.
  `reviewhost` is where turn review runs, `githubwatch` and `githubrelevance`
  watch and classify GitHub activity, `setup` is first-run discovery and the
  doctor's checks, and `server` is the HTTP API and the web viewer server with
  the embedded viewer assets.
- `daemon` is the daemon process (`mj daemon-run`) over the controller and the
  server, and `cli` is the `mj` command line, which joins the daemon, chat and
  TUI branches.

Keep the worker side and the daemon side independent: they talk over the relay
protocol, and neither imports the other. `go/worker-build-inputs.txt` lists the
packages the worker is built from, and a commit that touches none of them
leaves the worker's identity alone, so the daemon keeps its running workers
across the upgrade; a test fails when the worker imports a package the list
lacks. `client`, `chat` and `tui` must not import the daemon side, and the
daemon side must not import `chat` or `tui`; anything both need belongs in
`core` or `client`. Put new code in the lowest package that can hold it.

The web viewer's source is `web/` (its built bundle is embedded from
`go/internal/server/data/web/dist`), the Electron shell is `desktop/`, the npm
launcher packages are `npm/`, and the documentation site is `docs/`.

## Understand the Runtime Boundaries

Mjolnir is a session control plane: a persistent per-user daemon owns the
session store, and the terminal dashboard, the web viewer, and the one-shot
CLI commands are all clients of it. The detailed repository contracts are
maintained in [AGENTS.md](AGENTS.md). The most important contribution
boundaries are:

- Do not write logs to standard error while a surface owns the terminal.
  Controller-facing processes log to files under the Mjolnir data
  directory's `logs/`; never block or corrupt a surface that owns the terminal.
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
- The terminal dashboard and the web viewer render the same conversation
  state (`go/internal/chat`). Preserve machine-readable daemon output and shutdown
  semantics when changing shared code.
- Configuration and session provenance are versioned persisted formats. Make
  migrations, fallback behavior, and workspace ownership explicit rather than
  silently reinterpreting stored state.
- Do not add lint suppressions to make CI pass. Fix the underlying problem; if
  an external constraint genuinely requires an exception, document the
  invariant that makes it safe.

## Tests and Documentation

Add the smallest regression test that would have caught the problem.
[AGENTS.md](AGENTS.md) says which kinds of test are worth adding:

- Put a test beside the implementation, in a `_test.go` file of the same
  package.
- For state-machine changes, test the event transition or input handler
  directly instead of relying only on a manual TUI check.
- The tests in `go/cmd/mj` and `go/cmd/mj-worker` build and run the real
  programs in isolated instances: `termination_pty_test.go` for terminal
  restoration and signal behavior, plus the import, logging, store-divergence,
  daemon-startup, upgrade, instance, and ACP tests beside it.
- Use the scripts in `tests/e2e/` for flows that need a built `mj` and a
  process boundary, for example
  `tests/e2e/run-reliability.sh --scenario multi-client-happy-path --seed N <mj binary>`
  for multi-client daemon/dashboard reliability, `session_restart_chaos.sh`,
  and the Playwright web checks under `tests/e2e/web/`. There, `npm ci && npm
  test` runs the unit tests and the self-contained `deterministic` Playwright
  project, which needs no daemon; the `lab` project holds the live TUI/browser
  convergence case and runs only through
  `tests/e2e/run-browser-reliability.sh --seed N <mj binary>`. The scripts
  default to `go/bin/mj` where they have a default.
- Add negative controls for permission, protocol, persistence, cleanup, and
  terminal-lifecycle changes.
- Update the embedded guides in `go/internal/targets/data/docs/`, `docs/SSH.md`,
  `docs/AWS.md`, and the pages in `docs/src/content/docs/` when a user-visible
  command, keyboard action, setup flow, harness, target kind, configuration
  option, or limitation changes; `docs/scripts/sync-podman.mjs` copies the
  four runtime guides into the site during the dev, check, and build hooks.
  See [docs/README.md](docs/README.md) for source ownership and link checks.
  Update [README.md](README.md) when the front-door positioning,
  installation, compatibility, or primary quick start changes.
- Update [AGENTS.md](AGENTS.md) when an implementation invariant or contributor
  checklist changes.

During development, run targeted tests by package and name. Run Go tests
outside restricted sandboxes: the suite requires loopback TCP and Unix sockets.
For a change to Go code, run what exercises it before submitting:

```bash
gofmt -l go/
go/scripts/go-dev build ./...
go/scripts/go-dev vet ./internal/<package>
go/scripts/go-dev test ./internal/<package> -run <TestName> -count=1
```

Tests that use the daemon's store need PostgreSQL 16 or newer on your computer
(Debian: `apt install postgresql`; macOS: `brew install postgresql@16`). Put
`go/scripts/with-test-postgres.sh` before the command: it starts a throwaway
server for it and removes the server afterwards.

Test code must compile for macOS and Windows too, which no check-in lane runs:
`GOOS=darwin go vet ./...` and `GOOS=windows go vet ./...` in `go/`. Do not run
the whole module under `-race` locally; it takes over half an hour, and CI runs
every package under it after the push.

Documentation-only changes need diff review and the applicable documentation
checks, not a build. For website changes, run `npm run check`,
`npm run build`, and `PUBLIC_DOCS_BASE=/mjolnir npm run build` in `docs/`.

When changing the dictation helper, also run:

```bash
go -C go/voice-worker vet ./...
go -C go/voice-worker test -count=1 ./...
```

UI changes need proportionate manual validation in every affected surface.
Check the terminal dashboard and the web viewer separately; for layout changes,
include narrow and resized terminals. Also exercise the viewer when shared
rendering, session, review, or permission code affects those paths.
Include a screenshot or terminal recording for visible rendering changes.

Check-ins run CI on Linux only, in two workflows. `go.yml` runs when `go/`
changes: formatting, build and vet (also for macOS and Windows), the
exhaustive-switch check, cross-compilation of both programs, the dictation
helper, the dependency-license policy, and every package's tests under the
race detector, in shards.
`checks.yml` runs on every check-in: the tests of the release, image,
installer and source-checkout scripts, npm packaging, the web viewer's unit
and deterministic browser tests, and a deterministic multi-client reliability
scenario on a built `mj`, after which it installs from the checkout with
`scripts/install.sh`. The macOS lane (`.github/workflows/go-macos.yml`) and the
Windows lane (`.github/workflows/go-windows.yml`) each build, vet and test the
module and the dictation helper on a native runner, without the race detector;
the Windows lane also runs the installer test. Both lanes run nightly and on
manual dispatch (`.github/workflows/nightly.yml`) and for every release tag;
check-ins do not run them. A failing nightly lane opens or reopens its own
tracking issue, and that lane's next passing run closes it.
A newer commit cancels a pull request's superseded run; every commit pushed to master runs to completion. You do not need to reproduce
every runner locally, but consider terminal capabilities, path syntax,
filesystem behavior, subprocesses, audio dependencies, and platform-specific
packaging when changing portable code.

## Dependency and License Changes

Commit `go/go.mod` and `go/go.sum` (and the dictation helper's, under
`go/voice-worker/`) when a dependency changes; `go.yml` fails when
`go mod tidy` would change them. Mjolnir uses a reviewed, deny-by-default
dependency-license policy and ships generated notices for the Go modules
linked into its programs, the embedded web UI's font and npm packages, and the
native material it downloads at run time. Do not broaden an allowed license or
add an exception without explaining and reviewing the obligation it
introduces.

The policy is `go/scripts/notices/policy.go`: the allowed licenses, and the
exceptions, each pinned to a module version with its reason. A Go module
declares no license, so every license file at a module's root is identified
from its text and must be on the allow list. `go.yml` checks it on every
check-in for each module that provides a package to `mj`, `mj-worker` or the
dictation helper on any released platform. To check a dependency or policy
change locally:

```bash
go/scripts/check-licenses.sh
```

Generated third-party reports are release artifacts, not repository files. The
release workflow creates them when it packages each archive:
`go/scripts/notices` applies the same policy to the modules each binary really
linked and writes their license files as `THIRD_PARTY_GO_NOTICES.txt`, and
`scripts/generate-supplemental-third-party-notices.mjs` writes the rest from
the audited inputs. Do not regenerate or commit reports when bumping a version.

Keep the audited license inputs under `licenses/` current when changing bundled
native material or fonts. Release packaging fails if notice generation fails.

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

Releases are maintainer-driven. Do not bump the version (`PackageVersion` in
`go/internal/core/worker_build.go`) in a pull request.
The tagging runbook lives in [RELEASING.md](RELEASING.md).
