# Publish the Go build as a Linux release and let a person switch between Rust and Go

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md`.


## Purpose / Big Picture

Mjolnir (`mj`) is a terminal dashboard and background service (the "daemon") that runs coding agents as persistent sessions. Each session's agent runs inside a "worker" process (`mj-worker`) that the daemon starts and supervises. The product is written in Rust; a feature-for-feature Go build lives in `go/` (Go module `github.com/BrokkAi/mjolnir/go`, binaries `go/bin/mj` and `go/bin/mj-worker`, see `.agents/plans/go-port.md`). Rust and Go share the configuration file, the SQLite store, the daemon's HTTP API and the daemon-to-worker relay protocol, so either build can take over from the other on the same machine.

Today only the Rust build is released. After this change:

1. Every GitHub release also carries the Go build for Linux (x86_64 and arm64) as `brokk-mjolnir-go-vX.Y.Z-linux-amd64.tar.gz` and `brokk-mjolnir-go-vX.Y.Z-linux-arm64.tar.gz`, each with a `.sha256` sidecar, whenever that Go build passed its release checks. A person installs it with `curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_IMPLEMENTATION=go bash`.
2. The startup update check (the "would you like to upgrade?" prompt `mj` shows at most when it starts interactively) follows the implementation that is running: a Go install upgrades to the next Go build, a Rust install to the next Rust build. A Rust install can never be upgraded into Go by accident, and the reverse.
3. Settings has a new field, Advanced → Implementation, stored as `advanced.implementation = "rust" | "go"` in `config.toml`. Unset (the default) keeps whichever build is installed. Set to the other build, the next interactive start of `mj` downloads that build of the newest release, installs it in place, restarts into it, and the restarted `mj` replaces the running daemon. Sessions keep running; their workers move to the new build when they are idle. Switching back works the same way.

You can see it working by installing the Rust release, setting `advanced.implementation = "go"` in Settings, quitting and starting `mj` again: it prints that it is switching to the Go build, restarts, and `mj daemon status` shows a daemon whose executable is the Go `mj` (check `readlink /proc/<pid>/exe` against the installed file and `go version -m` on it). The automated proof is `tests/e2e/implementation_switch.py`, which runs both release builds against one isolated store and checks the daemon handoff in both directions.


## Orientation

The pieces this plan touches, and how they fit:

The release pipeline is `.github/workflows/release.yml`. A pushed tag `vX.Y.Z` (or `nightly.yml`, which tags and dispatches it) runs the full Rust CI (`ci.yml`), builds five platform archives named `brokk-mjolnir-vX.Y.Z-<rust target triple>.tar.gz` (`.zip` for Windows), each holding `mj`, `mj-voice-worker` and static `mj-worker-<triple>` binaries for the four session-target platforms, attaches them to a draft GitHub release, verifies the uploaded bytes, and publishes. Publishing makes it GitHub's "latest release", which is the update feed every `mj` reads. `publish-npm.yml` runs on `workflow_run` of this workflow and publishes npm only when the whole run concluded `success`. The release version is prepared by `cargo release minor --workspace --execute` (configured by `release.toml`), which bumps every Cargo package version and commits; the Go build keeps its own copy of the version in `go/internal/core/worker_build.go` (`const PackageVersion`), which nothing bumps today.

The Go build is produced by `go/scripts/build.sh`, which stamps the build identity (Git revision, commit time, worker input digest, release channel) with `-ldflags -X` and an `-overlay` that replaces `go/cmd/mj-worker/stamp.go`. It always writes into `go/bin/` and creates `go/bin/.mj-development-build`, a marker that makes binaries in that directory refuse the default instance; binaries copied elsewhere do not carry it. `go/voice-worker` is a separate Go module that needs cgo (it uses miniaudio through malgo, which loads ALSA at run time, so no ALSA headers are needed to build it). CI for Go is `.github/workflows/go.yml`; it is not part of `ci.yml`.

The startup update check is `mj-controller/src/controller/update.rs` in Rust (entry `check_prompt_and_apply`, called from `mj-cli` before the daemon or dashboard starts) and its line-for-line port `go/internal/controller/controller_update.go` (entry `CheckPromptAndApply`, called from `go/internal/cli/main.go`). It decides how `mj` was installed (`InstallMethod`: npm, npx, Homebrew, cargo, or Direct, meaning the curl installer's release archive), reads that channel's latest version, asks, and for a Direct install downloads the release archive, verifies its `.sha256`, stages every bundled binary in the install directory and renames them over the installed ones, then re-execs. Selection of the archive is `select_mj_asset`: the first asset whose name starts with `brokk-mjolnir-` and ends with `-<triple>.tar.gz`. Every Rust release since 2.0 uses that rule, and `install.sh` uses the regular expression `^brokk-mjolnir-.*-${RUST_TARGET}[.]tar[.]gz$`. Homebrew's tap (`BrokkAi/homebrew-tap`, `scripts/update-formulae.sh`) and the npm packager (`npm/scripts/package-release.mjs`) build exact names, and `install.ps1` looks only at `.zip`.

Which daemon runs is decided by every client at startup in `mj-cli/src/daemon.rs` (`daemon_build`, `decide_existing_daemon`) and its Go port, using `mj-client/src/build_identity.rs` (`compare_daemon_build`). A build is ordered by release version, then, within one version, by the commit time of its Git revision, and for one revision by the modification time of its executable file. A client whose build is newer replaces the daemon through the ordinary handoff, which leaves workers running; an older client uses the newer daemon and never replaces it. Workers carry their own "worker build id" (`<version>+<worker input digest>`); a daemon that finds a running worker with a different id replaces that worker the next time the session is idle (`mj-controller/src/controller/worker_restart.rs`, `upgrade_session_worker`), which is the ordinary worker upgrade.

Settings is generic over `config.toml`: `mj-client/src/settings/schema.rs` gives every key its default, label, help text and choices, and both the terminal Settings page (`mj-tui/src/setup/`) and the web Settings page (served by `mj-server/src/server/settings.rs`) render from it. The Go port mirrors it in `go/internal/client/settings_schema.go`. The configuration types are `mj-core/src/config/ui.rs` (`AdvancedConfig`) and `go/internal/core/config_ui.go`. Unknown keys are ignored when a configuration is loaded (`StoredConfig` does not deny unknown fields), so an older build reads a file that has the new key.


## Plan of Work

Milestone 1, the setting and the implementation-aware update check, in Rust. Add `enum Implementation { Rust, Go }` (serde lowercase) to `mj-core/src/config/ui.rs` and `implementation: Option<Implementation>` to `AdvancedConfig`, skipped when unset. Add it to the settings schema: default `null`, label "Implementation", choices `rust` and `go`, unset text "Keeps the installed build", and help text that says the switch happens the next time `mj` starts and that the Go build is published for Linux release installs. In `update.rs`, give the running build its implementation (a constant, `Rust`), read the preference with a narrow loader that never fails startup (a broken configuration reads as unset and is logged), and make asset selection take the implementation: Rust keeps `brokk-mjolnir-<tag>-<triple>.<ext>`; Go is `brokk-mjolnir-go-<tag>-<goos>-<goarch>.tar.gz` and exists only for Linux. The decision becomes: the wanted implementation is the preference or, when unset, the running one. When it is the running one, nothing changes except that a Go install reads the Go asset; a release without it is "nothing newer yet". When it differs, a Direct install switches without asking (the setting is the consent) to the newest release's other build, provided that release is not older than the running version; otherwise a one-line notice says why it stays. Package-manager installs get a notice with the install command, because npm and Homebrew own their files. The switch re-uses `download_apply_and_restart`. Tests: extend the asset-selection tests with the cross-implementation hazard (a Rust check never takes a Go asset and a Go check never takes a Rust asset, with the other build's asset listed first), add a loopback case for a switch and for "the newest release has no Go build", and extend the update-output golden with the new notices.

Milestone 2, the same in Go: `go/internal/core/config_ui.go`, `go/internal/client/settings_schema.go`, `go/internal/controller/controller_update.go` (running implementation `Go`) and their tests, ported from milestone 1. Copy the changed skill reference (`mj-core/assets/skills/mj/references/configuration.md`) with `go/scripts/sync-assets.sh`.

Milestone 3, the release. Make `cargo release` bump the Go version: a `pre-release-hook` in `release.toml` runs `scripts/sync-go-version.sh`, which rewrites `const PackageVersion` from `$NEW_VERSION`; cargo-release commits every change in the working tree, so the bump lands in the one release commit. Verify this with cargo-release itself in a throwaway worktree. Add `MJ_GO_PACKAGES` to `go/scripts/build.sh` (default `./cmd/...`) so a cross-compile can build only `mj` and `mj-worker`. Add `go/scripts/package-linux-release.sh`, which builds with `MJ_BUILD_CHANNEL=release`: for each of linux/amd64 and linux/arm64 the controller `mj`, the cgo voice worker (arm64 with `aarch64-linux-gnu-gcc`), and once each the four session workers `mj-worker-x86_64-unknown-linux-musl`, `mj-worker-aarch64-unknown-linux-musl`, `mj-worker-x86_64-apple-darwin`, `mj-worker-aarch64-apple-darwin` (pure Go, cross-compiled); writes Go third-party notices from `go version -m` of the built binaries and the module cache's license files; adds README, LICENSE and the shared `licenses/` files and the release notices the Rust archives carry; writes `release-manifest.json` with `scripts/write-release-manifest.mjs`; and tars each archive with its `.sha256`. In `release.yml`, add `build-go-linux` (starts with the Rust builds) and `check-go-linux` (after the Rust x86_64 archive): neither may fail the run, because a red run stops npm publication; each failing step is `continue-on-error`, and the job reports the outcome as an output plus an error annotation and step summary naming what failed. The release job downloads the Go archives only when `check-go-linux` says publish, and its uploaded-asset count becomes 11 plus 4 when Go is published. Backfills skip Go. Update `scripts/release-workflow.test.mjs`, `scripts/release-preflight.mjs` (published asset set may include the Go pair), `RELEASING.md`, and `install.sh` (`MJOLNIR_IMPLEMENTATION=go`, Linux only) with `scripts/linux-release.test.mjs`.

Milestone 4, the end-to-end switch check, which is also the release gate. `tests/e2e/implementation_switch.py --rust-mj <path> --go-mj <path>` copies both binaries into a scratch directory, gives the Rust copy the older file time, and in a fresh isolated instance: starts the Rust daemon by creating a workspace; runs the Go `mj` and checks it replaced the daemon (the daemon's `/proc/<pid>/exe` is the Go copy, the old PID is gone) and still lists the workspace; runs the Rust `mj`, now the older build, and checks it used the Go daemon without replacing it; makes the Rust copy newer and checks it takes the daemon back and lists the workspaces both created; and stops the daemon. Run it locally against Rust and Go built from one commit, then wire it into `check-go-linux` against the two x86_64 archives.


## Concrete Steps

All commands run from the repository root unless a directory is named. Inside a Mjolnir session, prefix every `mj` that a test runs with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID -u MJ_SESSION_BASH_ENV -u MJ_INSTANCE`, because those variables point at the live default instance and override `--instance`.

Rust checks for milestone 1:

    cargo test -p brokk-mj-controller update
    cargo test -p brokk-mj-client settings
    cargo test -p brokk-mj-core config
    cargo clippy -p brokk-mj-controller -p brokk-mj-client -p brokk-mj-core --all-targets -- -D warnings

Go checks for milestone 2 (from `go/`):

    go/scripts/go-dev test ./internal/controller -run 'Update|Asset|Release|Switch'
    go/scripts/go-dev test ./internal/client ./internal/core -run 'Settings|Config|Advanced'
    go vet ./internal/controller ./internal/client ./internal/core

Release tooling for milestone 3:

    node --test scripts/release-workflow.test.mjs scripts/linux-release.test.mjs
    MJ_BUILD_CHANNEL=release go/scripts/package-linux-release.sh --tag v3.0.0 --commit "$(git rev-parse HEAD)" --out /path/outside/the/repo

Switch check for milestone 4:

    cargo build -p brokk-mjolnir --bin mj
    go/scripts/build.sh
    python3 -I tests/e2e/implementation_switch.py --rust-mj target/debug/mj --go-mj go/bin/mj


## Validation and Acceptance

Acceptance is behaviour. With the Rust and Go builds made from one commit, `tests/e2e/implementation_switch.py` exits 0 and prints each handoff it observed, in both directions, on one store. The updater's loopback tests show that a Rust install with `advanced.implementation = "go"` and a release that carries the Go asset installs the Go archive (and only it), that a release without the Go asset yields the "staying on Rust" notice and changes nothing, and that neither build's normal update ever selects the other build's archive. In a release run, the Go archives appear as release assets with the job summary line "Go build published", or are absent with an error annotation naming the failed step, and the run's conclusion is unaffected either way.


## Idempotence and Recovery

Every step can be repeated. The switch check uses a fresh instance name per run and stops its daemon on every exit path; if it is killed, `mj --instance <name> daemon stop` with the same build cleans up, and `~/.config/mjolnir/instances/<name>` and `~/.local/share/mjolnir/instances/<name>` can be deleted. A failed switch at startup leaves the installed files untouched (staging completes before any rename) and keeps the current build running with a notice. A release whose Go jobs fail publishes the Rust build as before.


## Interfaces and Dependencies

In `mj-core/src/config/ui.rs`:

    #[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
    #[serde(rename_all = "lowercase")]
    pub enum Implementation { Rust, Go }
    // AdvancedConfig gains:
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub implementation: Option<Implementation>,

In `mj-controller/src/controller/update.rs`, the running implementation is `const RUNNING: Implementation = Implementation::Rust;` (Go: `core.ImplementationGo`), and archive names are produced in one function, `release_archive_name(implementation, tag, platform) -> Option<String>`, which both selection and tests use.

Release asset names: Rust `brokk-mjolnir-vX.Y.Z-<rust triple>.tar.gz|.zip` (unchanged); Go `brokk-mjolnir-go-vX.Y.Z-linux-amd64.tar.gz` and `brokk-mjolnir-go-vX.Y.Z-linux-arm64.tar.gz`, each archive a single top directory of the same name holding `mj`, `mj-voice-worker`, the four `mj-worker-<triple>` files, `README.md`, `LICENSE`, `licenses/` and `release-manifest.json`.


## Progress

- [x] (2026-12-09) Research: release pipeline, update check, build ordering, worker upgrade, settings schema, asset-name consumers (see Orientation and Decision Log).
- [x] (2026-12-09) Milestone 1: Rust setting (`advanced.implementation`, `Implementation::load_preference`), settings schema row (TUI and web goldens updated), implementation-aware update check with exact archive names, switch and "switch unavailable" outcomes; tests `neither_build_selects_the_other_builds_archive`, `a_switch_never_downgrades_and_waits_for_a_release_with_the_other_build`, and the extended `mj-update-output` golden. A switch to a newer release with a daemon over SSH asks first, as any upgrade does.
- [x] (2026-12-09) Milestone 2: Go port of milestone 1 (`core.Implementation`, `core.ImplementationLoadPreference`, settings schema, `controller_update.go` with `runningImplementation = core.ImplementationGo`), goldens copied byte for byte from Rust, skill asset synced with `go/scripts/sync-assets.sh`. The decision functions take the running build as a parameter (Rust commit "Decide build switches for a running build passed in"), so both implementations run the same cases against the same golden.
- [x] (2026-12-09) Milestone 3: `release.toml` pre-release hook runs `scripts/sync-go-version.sh` (proved with cargo-release 1.1.5 in a throwaway worktree: one "Release 3.1.0" commit held the Cargo bumps, Cargo.lock and `const PackageVersion = "3.1.0"`, file mode kept). `go/scripts/build.sh` takes `MJ_GO_PACKAGES`; `go/scripts/package-linux-release.sh` and `go/scripts/notices` build both archives (run locally end to end with the official Go 1.27.4 toolchain and the apt cross compiler from an Ubuntu 24.04 container: both archives, sidecars verify, arm64 voice helper is a cgo arm64 build of the release commit, 146 notice sections). `release.yml` gains `build-go-linux` and `check-go-linux`; `install.sh` takes `MJOLNIR_IMPLEMENTATION`; `RELEASING.md`, `scripts/release-preflight.mjs`, the install guide and `scripts/linux-release.test.mjs` updated (`node --test scripts/release-workflow.test.mjs scripts/linux-release.test.mjs`: 30 and 14 pass).
- [x] (2026-12-09) Milestone 4: `tests/e2e/implementation_switch.py` passes against the Rust dev build and the Go release archive made from one commit (ed824729b): a session's daemon moved Rust → Go → Rust, the older build used the newer daemon each time, the worker moved to the new build while idle, and a turn finished after each switch. Wired into `check-go-linux` on the tag's x86_64 archives.
- [x] (2026-12-09) Review of milestones 3 and 4 (code-review skill), fixed before commit: every step of the two Go jobs continues on error (a failed checkout or setup must not turn the run red and stop npm), with step timeouts taken from go.yml's build budget and the daemon's WORKER_UPGRADE_TIMEOUT; notices key modules by path and version and ask `go mod download` once; `build.sh` takes `MJ_GO_OUTPUT` so packaging leaves `go/bin` alone; the switch check waits for the old daemon to be reaped and derives its worker wait from the daemon's bound; `install.sh` installs the newest stable release that carries the Go build when the latest one left it out.
- [ ] The first nightly release after this lands is the first real run of `build-go-linux` and `check-go-linux`; read its summary for "published" or the "Go build not published" annotation.


## Surprises & Discoveries

- Observation: a Go archive named like the Rust ones (`brokk-mjolnir-go-vX-x86_64-unknown-linux-gnu.tar.gz`) would be picked by every deployed Rust updater and by `install.sh`, which take the first asset starting with `brokk-mjolnir-` and ending with `-<triple>.tar.gz`; existing Rust installs would silently turn into Go.
  Evidence: `select_mj_asset` and `is_mj_archive` in `mj-controller/src/controller/update.rs` (unchanged since 0c902697b, 2026-09-09); `install_mjolnir` in `install.sh`.

- Observation: nothing bumps the Go version at release time; `cargo release` changes Cargo versions only, so a released Go build would report an older version than its tag and prompt to upgrade forever.
  Evidence: `release.toml`; `go/internal/core/worker_build.go` history (bumped by hand during Go-port syncs).

- Observation: a failed job anywhere in `release.yml` makes the run conclude `failure`, and `publish-npm.yml` then skips npm publication.
  Evidence: `publish-npm.yml` condition `github.event.workflow_run.conclusion == 'success'`.


- Observation: cargo-release runs a pre-release hook even in a dry run (with `DRY_RUN=true`), once per workspace package, and does not expand `{{workspace_root}}` in hook arguments; `$WORKSPACE_ROOT` in the environment works.
  Evidence: dry run printed "bash: {{workspace_root}}/scripts/sync-go-version.sh: No such file"; with `sh -c "exec bash \"$WORKSPACE_ROOT/...\""` it printed "would set the Go PackageVersion to 3.1.0" per package.

- Observation: Homebrew's Go moves `LICENSE` out of `GOROOT` (`Cellar/go/<v>/LICENSE`), so the notices generator, which reads `$(go env GOROOT)/LICENSE`, fails there; official Go distributions and `actions/setup-go` keep it. The local run used the official toolchain from `golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64` (copy it out of the module cache and restore execute bits first).

## Decision Log

- Decision: name the Go archives `brokk-mjolnir-go-vX.Y.Z-linux-<goarch>.tar.gz`.
  Rationale: the names contain no Rust target triple, so no deployed Rust updater, `install.sh` or `install.ps1` can select them; Homebrew and npm use exact names. The GOOS-GOARCH suffix is the usual Go convention and says plainly which build it is.
  Date/Author: 2026-12-09, Claude.

- Decision: the preference is `advanced.implementation`, unset by default; unset keeps the installed build.
  Rationale: a person who installed the Go build with `install.sh` must not be switched back to Rust by a default. One owner per fact: the installed file says what runs, the setting says only what the person asked for, and the startup check reconciles the two.

- Decision: the switch happens in the startup update check, without a prompt, and never to an older release.
  Rationale: the setting is the person's consent. The check already runs before any daemon starts, already stages and replaces the bundle atomically and restarts, and the restarted build's ordinary startup replaces the daemon. Taking an older release would be a downgrade of the daemon and store, which Mjolnir does not support; when the newest release has no build of the wanted kind the notice says so and the next start tries again.

- Decision: rely on the existing build order for the daemon handoff.
  Rationale: both builds of a release come from the tagged commit, so they share version, revision and commit time, and the newer executable file wins. Both installers write fresh files (the self-updater copies into new files; `install.sh` uses `install -m 0755`, which does not keep the archive's time), so the build installed last takes over and the other one, still running in some terminal, uses its daemon instead of fighting it. Workers of the other build have a different worker build id and go through the ordinary idle worker upgrade. No new ordering rule is needed, and adding one would give the same question two owners.

- Decision: Go publication never decides the Rust release's outcome.
  Rationale: npm publishes only after a successful run, and the Go build is new; blocking Rust releases on it would stop the main product. Go failures are reported as error annotations and in the job summary, the Go assets are left out, and Go installs stay on their current version until a release carries the Go build again.

- Decision: gate Go publication on the end-to-end switch check, not on parity scripts.
  Rationale: the parity scripts under `go/scripts/parity` compare Go with the Rust commit pinned in `go/RUST_TARGET`, not with the tag. Running both release builds against one store tests what a person actually does and fails on a store, protocol or handoff mismatch.

- Decision: the preference is read from the configuration of the instance `mj` starts with, like every other setting.
  Rationale: the installed binary is shared by all instances on the machine, so two instances that explicitly ask for different builds would switch it back and forth at each start. Unset never switches, test instances are short-lived, and every switch says which setting caused it, so the conflict is visible and the person resolves it; a machine-level setting would be a second configuration mechanism for one key.
  Date/Author: 2026-12-09, Claude.

- Decision: a Go install from `install.sh` takes the newest stable release that carries the Go build; the updaters keep reading only the latest release.
  Rationale: a fresh install must not dead-end because the latest release left the Go build out, so the installer asks for the newest release that has it (one page of the release list, newest first). An installed Go build that finds no Go archive in the latest release has nothing to do yet and keeps running; it updates when a release carries the Go build again.
  Date/Author: 2026-12-09, Claude.

- Decision: Settings offers Advanced > Implementation only where both builds are published (Linux x86_64 and arm64), decided by `Implementation::published_for` in mj-core, which the updater's archive naming also asks.
  Rationale: elsewhere a choice of `go` could only ever produce a "not published" notice, a dead end the surface should not offer. A value the file already holds still shows on every platform so it can be cleared, and the startup notice still explains it. The Settings goldens render with a stored value, which looks the same on every platform, because the macOS and Windows lanes run the same shared goldens; the Advanced page description went back to its earlier text for the same reason.
  Date/Author: 2026-12-09, Claude (at the owner's request).

- Decision: the daemon image stays Rust.
  Rationale: out of scope; a Go client with `daemon.runtime = "container"` uses the image's Rust daemon of the same version and revision, which the build order already treats as the same build.


## Outcomes & Retrospective

(2026-12-09) Everything in the four milestones is on master. A Rust or Go release install updates within its own build, Settings > Advanced > Implementation switches an install between them at the next interactive start, and every release from the next nightly on builds the Go Linux archives and publishes them when the switch check passes. The switch itself needed no change to the daemon or worker: the existing build order (version, commit time, executable file time) and the ordinary idle worker upgrade already hand a store from one build to the other, which the end-to-end check proved in both directions in 15 seconds. What was missing was around it: a naming scheme deployed Rust updaters cannot mistake, the Go version in the release commit, the updater's choice of build, and a release job that cannot let the Go build hold back the Rust release.

Remaining: the first nightly release is the first run of `build-go-linux` and `check-go-linux` on GitHub's runners (a `preflight_tag` dispatch of release.yml would exercise them earlier, at the cost of a full release build including macOS). The daemon container image is still Rust only. The Go build is untested on a real macOS or Windows host and is not published for them.
