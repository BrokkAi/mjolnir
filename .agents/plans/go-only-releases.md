# Release Mjolnir as the Go build only

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md`.


## Purpose / Big Picture

Mjolnir (`mj`) is a terminal dashboard and a background service (the "daemon") that runs coding agents as persistent sessions; each session has a "worker" process (`mj-worker`) on the machine or container where the agent runs. The product exists as two builds of the same thing: the original Rust workspace at the repository root and a Go build under `go/`. Until now every release published the Rust build on every channel and, for Linux only, the Go build beside it under separate names.

The owner decided on 2026-12-09 that releases are the Go build only from the next one. After this plan:

- A release publishes the Go build for Linux (x86_64, arm64), macOS (Intel, Apple silicon) and Windows (x64), including the voice dictation helper (`mj-voice-worker`, which needs a C compiler because it links an audio library), through the GitHub release, the installers, npm and the daemon container image.
- A machine running any earlier Rust release moves to the Go build through its ordinary update check, with nothing for the person to do, and keeps its running sessions.
- The nightly workflow tests the Go build on macOS and Windows and, when it passes, cuts a Go release.
- No Rust artifact is built or published by `release.yml` or `nightly.yml`.
- The Rust source is deleted from the repository (owner decision later on 2026-12-09, Milestone 5): the Rust workspace, its tooling files and its check-in CI are gone, and what the Go build still needed from the Rust directories lives under `go/` or `scripts/`.

To see it working: dispatch `release.yml` as a preflight (it builds and packages everything and publishes nothing), download the archives it produced, and run `tests/e2e/implementation_switch.py` with the previous Rust release's Linux archive and the new archive: the Go build takes over the daemon and the session.


## Progress

- [x] (2026-12-09) The move from Rust to Go is one way in the Go build (`core.Implementation.CanSwitchTo`), and `tests/e2e/implementation_switch.py` is the one-way gate (commit 75a61e88f).
- [x] (2026-12-09) Read-only map of the release pipeline (the facts under Context and Orientation).
- [x] (2026-12-09) Milestone 1: `go/scripts/package-release.sh` builds the host system's archives under the canonical names (and the two Go-named Linux copies), the Go updater takes the canonical name and treats a release without it as an error, `install.sh` installs it on every platform, and the install page and configuration reference describe one build. Validated on Linux: the script run for real at 423e960f6 (four files, sidecars accepted by `sha256sum -c`, the x86_64 archive's contents as the table says), the gate from the downloaded v3.1.0 Rust archive to that archive (`PASS`), `go-dev test ./internal/controller`, `node --test scripts/linux-release.test.mjs`, and `install.sh` against the live v3.1.0 release into a scratch directory. Not run: the script's macOS and Windows branches (bash 3.2.57 parses it and runs its constructs; the dictation helper cross-builds for Windows with llvm-mingw), and `scripts/install-ps1.test.mjs`. `install.ps1` needed no change.
- [x] (2026-12-09) Milestone 2: `release.yml` builds, gates and publishes only the Go build; the daemon image and the session base image are built from Go; crates.io publishing is removed (`publish.yml` deleted). Also done here because of the decision to delete Rust: `scripts/bump-version.sh` and `scripts/package-version.mjs` (Go's `PackageVersion` is the one owner of the version), and `checks.yml`, the Rust-free check-in workflow that the release calls. Validated locally: `node --test scripts/release-workflow.test.mjs scripts/daemon-image.test.mjs scripts/bump-version.test.mjs` (59 pass), `npm test` in `npm/`, `actionlint` on the changed workflows, and the daemon image built for linux/amd64 with podman and with Docker BuildKit (`/opt/mjolnir/mj --version` prints `mj 3.1.0 (go)`, and the daemon starts in it and reports "Go build"), and the gate job's two shell steps run as shipped against the real v3.1.0 Rust archive and a Go build of this commit packed under the canonical name (`PASS`, with both archives carrying the tag v3.1.0, which is what a preflight of master sees until the version is bumped). Not run: the workflows themselves (Milestone 4), `go/scripts/package-release.sh` (Milestone 1 had not landed), and nothing on arm64, macOS or Windows.
- [ ] Milestone 3: Go test lanes on macOS and Windows, and `nightly.yml` releases the Go build.
- [ ] Milestone 4: a preflight run of `release.yml` on master passes and its archives pass the gate against the v3.1.0 Rust archive.
- [ ] Milestone 5: the Rust source is deleted. Inventory first (what under the Rust crate directories is still read, and what references Rust paths), then one pass: move what is needed, delete the rest, replace `ci.yml` with Rust-free checks, fix every reference. Written out under Plan of Work once the inventory is in.
  - [x] (2026-12-09) The moves and the removal. What the Go build and the other tools read from the Rust directories lives elsewhere (commits bf7a2623c to 80d5a688d): the four asset trees only under `go/` (`go/scripts/sync-assets.sh` deleted, `web/` builds into `go/internal/server/data/web/dist`), the worker identity helper at `go/scripts/worker_build_inputs.py`, the Jev corpus at `tests/jev-scenarios`, the proxy's two own wording files in `services/jev-proxy/src/`, and the e2e scripts read pins and the relay protocol from the Go source. The dependency-license policy is `go/scripts/notices/policy.go`, run by `go/scripts/check-licenses.sh` in `go.yml`'s static job and applied again when a release writes its notices. The Rust workspace, its tooling files, `ci.yml`, `macos.yml`, `windows.yml`, `platform-test-probe.yml` and the comparison tools are deleted in 85ca07d00 (1,624 files, 63,781,369 bytes). The last commit that has the Rust source is bc4e8afa3fae6924f846f43326c3366f1dacb144. Validated on Linux after the deletion: `go/scripts/build.sh`, `go vet` for linux, darwin and windows, the Go tests of `./cmd/mj`, `./cmd/mj-worker` and the packages that embed the assets, the script, npm, proxy and web viewer suites, and a rebuilt web bundle identical to the committed one. Not run: any workflow. Left as found: `.agents/evals/review-arms/rql_mock/verifier`, a Rust program of its own that the review-arms evaluation builds, so `git ls-files '*.rs'` lists its seven files beside the TUI's `goldens.rs`; and `docs/src/content/docs/custom-images.md`, which still names `mj-harness-install/assets/muse/runtime.json`.


## Surprises & Discoveries

- Observation: a released Rust `mj` installs whatever is in the archive that carries its platform's name. It checks only the asset name, the `.sha256` sidecar, a non-empty `mj` (or `mj.exe`) and unique file names; it does not look at the manifest or at which build the files are.
  Evidence: `git show v3.1.0:mj-controller/src/controller/update.rs`, `release_archive_name` (lines 702-712), `stage_archive_binary` (1339-1372). Releases up to 3.0.0 match by suffix (`select_mj_asset`).
- Observation: a released Rust `mj` treats a newer release without its platform's archive as an error ("no mj archive found for target"), while a released Go `mj` (3.1.0) treats a release without `brokk-mjolnir-go-<tag>-linux-<arch>.tar.gz` as "nothing newer" and silently stays.
  Evidence: v3.1.0 `update.rs` 670-683; `go/internal/controller/controller_update.go` 851-857 at 7e0ec519c.
- Observation: since Decision Cards (#1889) the Go build's store is revision 189 and its relay protocol 112; Rust stops at 188 and 111. A Rust `mj` that meets a store the Go daemon has opened refuses it with "Mjolnir database schema 189 requires at least build schema 189 ...; this build supports 188" and leaves the Go daemon running.
  Evidence: local run of `tests/e2e/implementation_switch.py` on 2026-12-09 (commit 75a61e88f).
- Observation: the old `release.yml` `ci` job passed `commit: ${{ needs.verify-version.outputs.commit }}` without listing `verify-version` under `needs`. GitHub evaluates that to an empty string without an error, so `ci.yml` fell back to `github.sha`: a preflight whose `preflight_commit` was not the dispatched ref's head ran CI on another commit than it built. The new CI jobs need `verify-version`, and `scripts/release-workflow.test.mjs` fails any job that reads `needs.<job>` without needing it.
  Evidence: `actionlint` 1.7.12 on the old file: `property "verify-version" is not defined in object type {}` at the `ci` job.
- Observation: in a called workflow `github.workflow` is the caller's name, so two reusable workflows that key workflow-level concurrency on it share one group when one caller runs both, and a group keeps one running and one pending run and cancels the rest. `go.yml` and `checks.yml` therefore start their group with their own name; `go-macos.yml` and `go-windows.yml` have no workflow-level concurrency.
  Evidence: the note in `windows.yml`, and GitHub's rule that a new pending run in a group cancels the pending one.
- Observation: `actions/upload-artifact` with several paths and `if-no-files-found: error` fails only when no path matches, so a build job that lost one of its files would upload the rest and pass. The release job is the one place that decides what a release carries: it lists the downloaded files and refuses anything but the fourteen names from `scripts/plan-release.mjs`, in a preflight too.
- Observation: `go/scripts/build.sh` builds in a tree without Git when `MJ_BUILD_REVISION`, `MJ_BUILD_COMMIT_TIME` and `MJ_WORKER_INPUTS_ID` are set (`-buildvcs=true` does not fail when there is no repository at all), and it always marks its output directory as a development build unless `MJ_BUILD_CHANNEL=release`. The daemon image keeps the non-release channel it had under Rust, so its build stage installs `mj` and `mj-worker` from build.sh's output directory into `/opt/mjolnir`, which carries no mark.
  Evidence: local image builds on 2026-12-09 with podman 6.2.1 and Docker 29.10.1 (BuildKit); `/opt/mjolnir` holds `mj`, `mj-worker` and the `mj-worker-x86_64-unknown-linux-musl` link only.
- Observation: `scripts/generate-supplemental-third-party-notices.mjs` needed `cargo metadata` only for what the Rust build linked (mimalloc, jemalloc, zstd, Oniguruma, the SQLite amalgamation, `cfg_aliases`) and for its inventory of the Cargo graph. None of it is in a Go build, whose modules `go/scripts/notices` covers; what remains needs only Node and the web UI's locked packages.
- Observation: the Go Linux archive is about the size of the Rust one (v3.1.0: 157 MB against 151 MB), and npm's publish limit was measured between about 150 MB and 198 MB (`.agents/plans/1269-per-architecture-macos-packages.md`). The npm platform packages hold nearly the whole archive, so they are close to that limit and only a real publish shows whether they pass.
  Evidence: `gh api repos/BrokkAi/mjolnir/releases/tags/v3.1.0` asset sizes.
- Observation: `install.sh` is served from master, so it changes for everyone at the push, while the latest release stays v3.1.0 (the Rust build under the platform's name, the Go build for Linux under its own) until the first Go-only release. Accepting `MJOLNIR_IMPLEMENTATION=go` as a no-op, as Milestone 1 said, would have installed the Rust build for someone who asked for Go in that window. And v3.1.0's Go `mj --version` prints `mj 3.1.0`, without `(go)`. So `go` means "the Go build or nothing": it prefers the Go-named archive where a release has one, and accepts an archive as the Go build by that name or by `mj --version` ending in `(go)`.
  Evidence: `install.sh` run against the live release on 2026-12-09 into a scratch directory: `go` installed `brokk-mjolnir-go-v3.1.0-linux-amd64.tar.gz`, whose `mj --version` printed `mj 3.1.0`; `go` with `MJOLNIR_VERSION=v3.0.0` was refused.
- Observation: on Windows, Git Bash rewrites `/d/a/...` in a program's arguments but not inside a file the program reads. `go/scripts/build.sh` wrote such paths into the `-overlay` file that stamps the worker; Go takes a path like that for one on the current drive, so the overlay would have matched nothing and the Windows job would have packaged workers without a stamp, which `mj` refuses. build.sh now writes Windows paths there, and the packaging script reads every bundled worker's stamp from the file on every host, so a build without it fails the job. Reasoned from Go's source and not run on Windows.
  Evidence: `cmd/go/internal/fsys.abs` in Go 1.27.4 joins a rooted path without a volume to the current directory's volume.
- Observation: the release check compares each extracted file's mode with the manifest, and Node on Windows reports 0666 for every file. The Windows zip is written by `go/scripts/zipdir` (Go's `archive/zip`), which stores the mode the file system reports on any host, so the archive and the manifest agree whatever the runner has installed; `unzip` restores a stored mode exactly, without the umask.
  Evidence: a zip of the Linux bundle written by zipdir extracts with `unzip` to the same content and modes.
- Observation: the Go `mj` for Linux is not a static binary: it loads `libc.so.6`, `libdl.so.2` and `libpthread.so.0` through the GNU loader (no versioned symbols), so Alpine is still not a controller target; only the workers are static. The dictation helper is linked by the build host's gcc and needs that host's glibc generation (GLIBC_2.34 when built on this Fedora host); the Rust helper was held to glibc 2.28 by `scripts/verify-linux-release-elf.sh`, which nothing runs on the Go archives. Dictation on an old distribution may therefore stop working; building the helper on an older base would restore the floor.
  Evidence: `readelf -dW` and `readelf --version-info` on the packaged `mj` and `mj-voice-worker`.
- Observation: with no release carrying the Rust build, the Go updater's switch path (`availableUpdateSwitch`, the "not published" and "older release" notices, `managedSwitchNotice`) cannot be reached in a shipped Go build, whose running build is always Go; only the one-way notice can. The path and its tests stay for now and can go with the Rust source.


## Decision Log

- Decision: the Go archives take the names the Rust archives had: `brokk-mjolnir-<tag>-<triple>.tar.gz` for `x86_64-unknown-linux-gnu`, `aarch64-unknown-linux-gnu`, `x86_64-apple-darwin`, `aarch64-apple-darwin`, and `brokk-mjolnir-<tag>-x86_64-pc-windows-msvc.zip`, each with a `.sha256` sidecar.
  Rationale: this is the only way a deployed Rust updater, the npm packager, the Homebrew formula and the installers find the new build without being changed, which is what "existing Rust installs move to Go" requires. The earlier plan (`.agents/plans/go-linux-release-and-implementation-switch.md`) chose separate names precisely to prevent this; the owner has now asked for it.
  Date/Author: 2026-12-09 / owner decision, recorded by the coordinating agent.
- Decision: for Linux the release also publishes `brokk-mjolnir-go-<tag>-linux-{amd64,arm64}.tar.gz` and sidecars, byte-identical copies of the two Linux archives, until a later release drops them.
  Rationale: Go installs of 3.1.0 look only for that name and stay silently on 3.1.0 without it. The new Go updater looks for the canonical name, so one hop is enough.
  Date/Author: 2026-12-09 / coordinating agent.
- Decision: the release gate is the Go CI (`go.yml`), the Go macOS and Windows lanes, and the one-way switch test run from the newest Rust release's Linux archive (v3.1.0) to the new archive. `ci.yml` (Rust) no longer gates a release.
  Rationale: the gate must prove what the release does to an existing install.
  Date/Author: 2026-12-09 / coordinating agent.
- Decision: crates.io publishing stops. `cargo install brokk-mjolnir` users keep their last Rust version and see no update.
  Rationale: cargo cannot install a Go program. The docs say to reinstall with the installer.
  Date/Author: 2026-12-09 / coordinating agent.
- Decision: the version bump stays `cargo release` (which also rewrites Go's `PackageVersion` through `scripts/sync-go-version.sh`) until the Rust source is removed.
  Rationale: the workspace version, `Cargo.lock` and the Go constant are checked against the tag in several places; replacing the bump tool is separate work and not needed to stop publishing Rust.
  Date/Author: 2026-12-09 / coordinating agent. Superseded the same day by the next entry.
- Decision: the Rust source is deleted from the repository as part of this cutover. Go's `PackageVersion` (`go/internal/core/worker_build.go`) is the one owner of the version; `scripts/bump-version.sh <minor|patch|X.Y.Z>` rewrites it and replaces `cargo release`; no workflow installs a Rust toolchain; `ci.yml`, `macos.yml`, `windows.yml` and `publish.yml` go, and their non-Rust checks (script tests, web viewer) move to a Rust-free workflow.
  Rationale: owner decision ("we should just delete rust from the repo"). The Go build is what ships, the store and protocol have already moved past what Rust can read, and keeping a second, unreleased implementation costs CI time and misleads readers.
  Date/Author: 2026-12-09 / owner decision, recorded by the coordinating agent.
- Decision: the daemon container image is built from the Go build in the same release.
  Rationale: a Go `mj` in daemon-container mode starts the release's image; a Rust daemon in that image would speak relay protocol 111 to a 112 client and keep the store at 188.
  Date/Author: 2026-12-09 / coordinating agent.
- Decision: archives are not signed or notarized, as today.
  Rationale: the Rust archives were not; the installers and the updater strip the macOS quarantine attribute. Signing is separate work.
  Date/Author: 2026-12-09 / coordinating agent.
- Decision: the two transitional Go-named Linux copies travel inside the artifacts `archive-x86_64-unknown-linux-gnu` and `archive-aarch64-unknown-linux-gnu`, not in an artifact of their own.
  Rationale: an artifact then holds exactly what the release publishes for its target, so the release job, the backfill import and the planner keep one unit (`archive-<triple>`) and one download. `scripts/plan-release.mjs` (`archiveFiles`, `releaseAssets`) is the one list of the fifteen assets; the workflow tests and `scripts/release-preflight.mjs` read it.
  Date/Author: 2026-12-09 / Milestone 2 agent.
- Decision: a backfill still reuses a tag's archive artifacts and builds what is missing, now per operating system (a build job uploads all of its system's archives, so it reruns unless all of them exist), and the gate runs on whatever a backfill is about to publish. The `notices_script_ref` input is removed.
  Rationale: the gate is what makes "no Rust artifact is published" structural: a tag from before the cutover has Rust archives under the same artifact names, and the gate refuses them. `notices_script_ref` existed for Rust tags whose own notices script could not read their tree; a Go tag's notices come from the tag, and an older tag cannot be built by this workflow at all.
  Date/Author: 2026-12-09 / Milestone 2 agent.
- Decision: the daemon image is built on the channel it had under Rust (not `release`), optimized (`MJ_GO_OPTIMIZE=1`).
  Rationale: `publish-daemon-image.yml` never passed `MJ_BUILD_CHANNEL` to the Rust build either, so the daemon inside the image stages its own worker for the sessions it starts, through the `mj-worker-<musl triple>` link beside it. Changing the channel would change that behaviour and is not needed to move the image to Go.
  Date/Author: 2026-12-09 / Milestone 2 agent.


## Outcomes & Retrospective

Nothing yet.


## Context and Orientation

All paths are relative to the repository root. Line numbers are at commit 7e0ec519c.

The Go build. `go/scripts/build.sh` builds `go/cmd/mj` and `go/cmd/mj-worker` with `CGO_ENABLED=0` and stamps the build identity (Git revision, commit time, worker input digest, release channel, daemon image name). The release version is the constant `PackageVersion` in `go/internal/core/worker_build.go`. The main module is pure Go, so `mj` and `mj-worker` cross-compile for every target from any host. The voice helper is a separate module, `go/voice-worker`, whose binary is named `mj-voice-worker`; it uses cgo (the mechanism by which Go links C code) through the `malgo` audio library: ALSA on Linux, CoreAudio on macOS, WASAPI on Windows. `go/scripts/package-linux-release.sh` assembles the two Linux archives today: `mj`, `mj-voice-worker`, four session workers named by target triple (`mj-worker-x86_64-unknown-linux-musl`, `mj-worker-aarch64-unknown-linux-musl`, `mj-worker-x86_64-apple-darwin`, `mj-worker-aarch64-apple-darwin`), `README.md`, `LICENSE`, `licenses/` and `release-manifest.json`. Everything Linux-specific in it is listed under Plan of Work, Milestone 1.

A "target triple" is the Rust name of a platform, such as `aarch64-apple-darwin`. The archives, the worker file names, the npm packager and the installers all use these names and keep using them.

What each archive must contain, because existing consumers check it:

    target                       files besides README, LICENSE, licenses/, release-manifest.json
    x86_64-unknown-linux-gnu     mj, mj-voice-worker, the four mj-worker-<triple>
    aarch64-unknown-linux-gnu    the same
    x86_64-apple-darwin          the same plus mj-worker (the Mac's own session worker)
    aarch64-apple-darwin         the same plus mj-worker
    x86_64-pc-windows-msvc       mj.exe, mj-voice-worker.exe, the two linux-musl workers

Every archive has one top-level directory named like the archive without its extension, a `release-manifest.json` whose `target` is the triple (`scripts/write-release-manifest.mjs`), and a sidecar `<archive>.sha256` in `shasum -a 256` format (`<hex>  <name>`).

The updater. `go/internal/controller/controller_update.go` decides what an installed `mj` does at startup. `releaseArchiveName` (lines 897-912) maps a build and a platform to an asset name; today the Go build maps to `brokk-mjolnir-go-<tag>-linux-<arch>.tar.gz` and only where `core.Implementation.PublishedFor` (`go/internal/core/config_ui.go`) says it is published, which is Linux. `core.Implementation.CanSwitchTo` makes the move to Go one way. The Rust original is `mj-controller/src/controller/update.rs`; released copies cannot change.

The channels. `install.sh` (repository root, fetched from master by `curl`) picks an asset from the latest release: by default the Rust triple name, with `MJOLNIR_IMPLEMENTATION=go` the Go name on Linux only, and it requires `mj-voice-worker` and both linux-musl workers in the archive (and `mj-worker` on macOS). `install.ps1` takes the one `brokk-mjolnir-*-x86_64-pc-windows-msvc.zip`. The npm packager (`npm/scripts/package-release.mjs`) reads the four `.tar.gz` archives by triple name and copies `mj`, `mj-voice-worker`, `mj-worker` (macOS) and workers into four platform packages; `publish-npm.yml` runs after a successful release and expects exactly ten assets that are neither Go-named nor `daemon-image.txt`. The Homebrew tap (another repository, self-updating; leave it alone) uses the four non-Windows names. The daemon image (`containers/Containerfile.daemon`, `publish-daemon-image.yml`, `scripts/build-daemon-image.sh`) builds Rust `mj` and a musl `mj-worker` from source into `/opt/mjolnir/`. `publish-session-base-image.yml` builds a Rust `mj` only to run `mj image base`. `publish.yml` publishes 34 crates.

The workflows. `release.yml` runs on a `v*.*.*` tag or by dispatch. A dispatch with `preflight_tag` and `preflight_commit` builds, packages and checks everything and publishes nothing; that is how this plan is validated. Its jobs today: `verify-version` (plans what to build through `scripts/plan-release.mjs`, whose `TARGETS` are the five triples), `ci` (calls `ci.yml`, the Rust CI), `release-notices`, Rust build jobs per platform, five `package-<triple>` jobs, `build-go-linux` and `check-go-linux` (the Go archives and the switch gate), `package-crates`, `package-npm`, `release` (drafts, verifies byte for byte, publishes, dispatches `publish.yml`) and `desktop`. `scripts/release-workflow.test.mjs` (run by `ci.yml`) executes the packaging shell of each `package-<triple>` job against fixtures and ties job names and conditions to `plan-release.mjs`; `scripts/release-preflight.mjs` describes what a published release must contain. `go.yml` is the Go CI: static checks and seventeen test legs under the race detector, on Linux only, triggered by pushes that touch `go/`; it is not callable from another workflow today. `nightly.yml` runs the Rust macOS and Windows lanes (`macos.yml`, `windows.yml`) at 05:41 UTC and, when both pass and `ci.yml` passed on the commit, bumps the minor version with `cargo release`, tags and dispatches `release.yml`. The organisation allows five concurrent macOS runners, so macOS work is kept to one job at a time.

The gate. `tests/e2e/implementation_switch.py --rust DIR --go DIR` takes two unpacked archives (each needs `mj` and `mj-worker-<arch>-unknown-linux-musl`), starts a session under the Rust build, installs the Go build over it, and checks that the Go build takes the daemon and the session and that the Rust build can no longer take them back.


## Plan of Work

Milestone 1, packaging and consumers. Turn `go/scripts/package-linux-release.sh` into `go/scripts/package-release.sh`, which builds the archive or archives for the host's operating system: on Linux both Linux targets (cross-compiling the voice helper for arm64 with `aarch64-linux-gnu-gcc`, as today), on macOS both Darwin targets (the voice helper with `CGO_ENABLED=1` and `CC="clang -arch x86_64"` or `-arch arm64`), on Windows the one zip (the voice helper with the runner's MinGW gcc; `mj.exe`; run under Git Bash). The Linux-specific parts to generalise are the archive name and loop, the missing `.exe` suffix in `build()`, the C compiler choice, the native `mj-worker` copy for macOS, `chmod`, `tar` versus `zip`, `sha256sum` versus `shasum -a 256`, the manifest target, and the self-check (which must run on every host: `mj --version` prints `mj <version> (go)` and the bundled native worker reports its build id). The archives are named and laid out as the table above says; on Linux the script also writes the two `brokk-mjolnir-go-<tag>-linux-<goarch>.tar.gz` copies. In the Go build, `core.Implementation.PublishedFor` becomes true for the Go build on all five platforms and false for Rust, `releaseArchiveName` returns the canonical name for the Go build, and a missing archive for the running platform in a newer release is an error as it is in Rust. `install.sh` installs the canonical archive on every platform, accepts `MJOLNIR_IMPLEMENTATION=go` as a no-op and refuses `rust` with one sentence saying Mjolnir is released as the Go build; `install.ps1` is unchanged apart from expecting `mj-voice-worker.exe` if it lists files. Update `scripts/linux-release.test.mjs`, `scripts/install-ps1.test.mjs`, the Go update tests and `docs/src/content/docs/install.md` (remove the cargo and build-choice sections, say what a Rust install will do).

Milestone 2, the release workflow. Rewrite `release.yml` around three build jobs that each run `go/scripts/package-release.sh` on its own runner (`ubuntu-latest`, `macos-latest`, `windows-latest`) and upload `archive-<triple>` artifacts, which is the name the `release` job and `package-npm` already download. Remove the Rust build and package jobs, `package-crates`, the `publish.yml` dispatch and the `cargo about` notices (the Go notices generator `go/scripts/notices` and `scripts/generate-supplemental-third-party-notices.mjs` remain; the archives carry `licenses/THIRD_PARTY_GO_NOTICES.txt`). The `ci` job calls `go.yml` (add `workflow_call` with a `commit` input to it) and the two lanes of Milestone 3. `check-go-linux` becomes a required gate named for what it proves: it downloads the newest Rust release's x86_64 Linux archive (`gh release download v3.1.0`), unpacks it beside the new x86_64 Linux archive and runs `tests/e2e/implementation_switch.py`; a failure fails the release. The `release` job's asset list is `daemon-image.txt`, five archives and sidecars, and the two transitional Go-named Linux copies and sidecars (fifteen files). Adjust `scripts/plan-release.mjs` (builds are now three host jobs), `scripts/release-workflow.test.mjs`, `scripts/release-preflight.mjs`, `publish-npm.yml` (the count of ten still holds; `npm/scripts/package-release.mjs` reads the version from `go/internal/core/worker_build.go` or keeps `Cargo.toml`, whichever the tag check uses) and `RELEASING.md`. Build the daemon image from Go: `containers/Containerfile.daemon` gets a Go build stage that produces `/opt/mjolnir/mj`, `/opt/mjolnir/mj-worker` and the `mj-worker-<musl>` symlink with the identity passed as build arguments (`MJ_BUILD_REVISION`, `MJ_BUILD_COMMIT_TIME`, `MJ_WORKER_INPUTS_ID`, since the image build has no Git checkout), and `scripts/build-daemon-image.sh`, `publish-daemon-image.yml` (worker build id from `go/worker-build-inputs.txt`, path filters under `go/`) and `scripts/daemon-image.test.mjs` follow. `publish-session-base-image.yml` builds the Go `mj` to run `mj image base`.

Milestone 3, lanes and nightly. Add `go-macos.yml` and `go-windows.yml`, reusable workflows that on a native runner build the module and the voice helper, vet, and run the tests (macOS: the whole module without the race detector in one job; Windows: at least `./cmd/mj-worker`, `./cmd/mj`, `./internal/worker`, `./internal/workerbin`, `./internal/workerstaging`, `./internal/targets`, `./internal/core`, and `node --test scripts/install-ps1.test.mjs`). Expect failures on first contact with real hosts; fix them in Go, never by skipping. Change `nightly.yml` to call these two lanes, keep the issue reports, and gate its `release` job on `go.yml`'s result for the commit instead of `ci.yml`'s. Remove the Rust `macos.yml` and `windows.yml` only if nothing else calls them (`ci.yml` does on tags; leave them if so and say so in Progress). This closes #1882.

Milestone 4, proof. Dispatch `release.yml` with `preflight_tag` and `preflight_commit` on master, read every job, download the Linux x86_64 archive artifact and run the gate locally against the v3.1.0 Rust archive, and install the macOS and Windows archives' file lists against the table above. Dispatch `nightly.yml` manually (`-f lanes=...`; a manual run never releases) to see both Go lanes.


Milestone 5, delete the Rust source. It starts only after Milestones 1 to 3 are on master, because they rewrite the same workflows and scripts. An inventory on 2026-12-09 (at 82f23502b) found the following; each item is either moved, rewired or deleted in this milestone. The Rust workspace is the 33 `mj-*` directories plus `voice-worker/` (1,964 tracked files, 63 MB), `Cargo.toml`, `Cargo.lock`, `clippy.toml`, `release.toml`, `rust-toolchain.toml`, `.cargo/`, `proptest-regressions/`, `licenses/about.toml`, `licenses/about.hbs`, `licenses/deny.toml` and `.github/actions/cache-rust-dependencies/`. Every workspace member has a Go counterpart under `go/`.

What the Go build and the other tools still read from the Rust directories, and where it goes:

- The four asset trees that `go/scripts/sync-assets.sh` copies (`mj-core/assets`, `mj-harness-install/assets`, `mj-accounts/assets`, `mj-server/src/web/dist`) are byte-identical to their copies under `go/internal/{core,harnessinstall,accounts}/assets` and `go/internal/server/data/web/dist`. The `go/` copies become the only ones and `sync-assets.sh` is deleted. `web/vite.config.ts` writes its bundle to `../go/internal/server/data/web/dist`. Readers to repoint: `tests/e2e/web/dist-server.js`, `tests/e2e/web/dist.unit.test.mjs`, `scripts/generate-supplemental-third-party-notices.mjs` (fonts, and the ONNX `runtime.json` now at `go/internal/githubrelevance/data/`), `docs/scripts/sync-podman.mjs` with `docs.yml`'s path filters (the configuration reference and `mj-targets/docs/{DOCKER,PODMAN}.md`, now under `go/internal/targets/data/docs/`), `tests/e2e/claude_stripped_credentials.py`, `tests/e2e/codex_linked_login.py`, the path filters of `go.yml` and `publish-session-base-image.yml`, `licenses/SOURCE.md`, `docs/src/content/docs/custom-images.md`, and `AGENTS.md`.
- `mj-core/worker_build_inputs.py` moves to `go/scripts/worker_build_inputs.py`, without its Cargo-only branch (`.cargo_vcs_info.json`). Callers: `go/scripts/build.sh`, the packaging script, `go/cmd/mj/main_test.go`, `go/cmd/mj-worker/main_test.go`, `scripts/build-daemon-image.sh`, `publish-daemon-image.yml`. The digest covers only the listed paths, so the Go worker's identity does not change. Its three Rust tests (identity ignores a docs-only commit and follows a worker input; the override wins; no Git falls back to the revision) are rewritten as one Go test beside `TestWorkerBuildInputsCoverEveryPackageTheWorkerImports`. `mj-core/worker-build-inputs.txt` is deleted; `go/worker-build-inputs.txt` loses its header's references to it.
- `mj-core/tests/jev-scenarios` (394 JSON files, read only by four Python scripts under `scripts/`) moves to `tests/jev-scenarios`; the scripts' `FIXTURES` constants and `.agents/docs/jev.md` follow.
- `services/jev-proxy` imports five JSON files from Rust directories. Three have identical Go copies (`go/internal/core/data/activity/eot_glide_questions.json`, `question_locator.json`, and `go/internal/core/testdata/activity_question_locator/question_locator_glide_example_n3.json`): import those. Two are read by nothing but the proxy (`mj-core/src/activity/handback_questions.json`, `mj-worker/src/acp/afk_question_glide.json`): move them into `services/jev-proxy/src/`. The six Python scripts that read the same wording files follow. The proxy's fixture `tests/fixtures/eot-glide-worker.json` was regenerated by a Rust test; the Go test that compares its own identical copy (`go/internal/worker/testdata/relay_verdict/`) gains the `MJ_UPDATE_GLIDE_FIXTURE` path that also writes the proxy's file.
- `tests/e2e/antigravity_owned_mcp_grants.py` reads a Rust test fixture; point it at `go/internal/worker/testdata/acp/antigravity_project_grants.json`. The scripts that read pins out of `mj-core/src/harness_runtime.rs` (`claude_stripped_credentials.py`, `codex_linked_login.py`, `delegation.py`, `dsh_native_subagent_patch.py`, `reliability_lab.py`, `steer_live.py`) and `session_restart_chaos.sh` (`mj-core/src/relay.rs`) read the Go files instead; check each regular expression against the Go spelling by running the parse.
- Go tests that read outside `go/`: `go/internal/sessionwiki/sessionwiki_adapter_test.go` compares the `brokk-sessionwiki` version in `Cargo.lock` with `docs/src/content/docs/sessions.md`; give the ported version one Go constant and compare the doc with that.

What is rewired:

- Check-in CI. `ci.yml`, `macos.yml`, `windows.yml` and `platform-test-probe.yml` are deleted. Their non-Rust checks live in the Rust-free workflow Milestone 2 adds: the script tests (`scripts/test-update-runson-launch-template.sh`, `scripts/test-nightly-issue.sh`, `node --test` of the release, daemon image, Linux release and bump-version tests), the web viewer job (`npm test` in `tests/e2e/web`), and the reliability smoke (`tests/e2e/run-reliability.sh --scenario multi-client-happy-path --seed 1 <mj>`) with a Go `mj` and worker built with the `mjtesthooks` tag. `reliability.yml` keeps its crash, browser and soak jobs on Go binaries and loses the job that was `cargo test`.
- The licence policy. `cargo deny` with `licenses/deny.toml` was the only gate on dependency licences. `go/scripts/notices` already fails for a module without a licence text; it gains the allow-list from `deny.toml` (SPDX identifiers) and `go.yml`'s static job runs it. `licenses/SOURCE.md` and the packaging script stop naming `THIRD_PARTY_LICENSES.html` (cargo-about's output).
- The source-checkout scripts. `scripts/install.sh` (which the owner uses to install a live build), `scripts/run.sh` and `scripts/lib/build.sh` build the Go build: `MJ_BUILD_CHANNEL` as today's script chooses, binaries and both Linux workers beside `mj` where the workers are looked up, the same install location and the same refusal to run while a build is in progress. Their tests (`scripts/install.test.mjs`, `run.test.mjs`, `build-alignment.test.mjs`) follow and join the check-in workflow. `scripts/import-e2e-run.sh` defaults to Go. `scripts/build-session-base-image.sh` runs the Go `mj`.
- `tests/e2e` scripts whose default binary is under `target/` take `go/bin/mj` and `go/bin/mj-worker` as defaults. `ssh_remote_daemon.py` runs a `cargo test`; port that invocation to the Go test of the same name or delete the step and say which. `live_checkpoint_native_copy.py` needs a Rust example binary with no Go counterpart: delete it and record it under Outcomes.
- Tooling files: `mise.toml` and `mise.lock` lose the Rust and cargo tools; `.gitignore`, `.dockerignore` and `.slopcop/config.toml` lose Rust entries; `desktop/electron/daemon.ts` keeps `~/.cargo/bin` as a place an old install may be.

What is deleted with no replacement, by decision: the Rust workspace and tooling files listed above; `go/scripts/parity/`, `go/scripts/blackbox/`, `go/scripts/rust-replay.py`, `go/RUST_TARGET` and `go/scripts/sync-assets.sh` (comparison tools with nothing left to compare against; they are in history); the Rust-only scripts (`build-linux-worker.sh`, `build-linux-cli.sh`, `setup-linux-cli-toolchain.sh`, `test-linux-cli-runtime.sh`, `check-crate-boundaries.mjs`, `check-crate-size.py`, `measure-crate-builds.py`, `crate-fan-out/`, `register-crate.py`, `sweep-target.sh`, `sync-go-version.sh`, `test-utility-llm-live.sh`, `dev-remote.ps1` unless it can drive the Go build as is); `mj-import/examples/guardian_eval_tool.rs` and four unread AWS fixtures; the tracked binary `go/voice-worker/voice-worker`, which was committed by accident. The `// Port of mj-.../x.rs` header comments in the Go files stay: they say where the code came from and nothing parses them any more.

Documents: `AGENTS.md` (the product section, the subprocess rule's clippy sentence, harness pins, style, the macOS and Windows CI section, validation commands), `CONTRIBUTING.md` (build, layout, checks, licence gate), `README.md`, `RELEASING.md`, `docs/README.md` (the screenshot command is the Go test `go/internal/tui/docs_screenshots_test.go`), `docs/src/content/docs/{install,troubleshooting,daemon-ssh}.md`, `docs/SSH.md`, and the living standards `.agents/PLANS.md` (one example line), `.agents/docs/jev.md` and `.agents/docs/schema-migrations.md`. Historical plans and notes under `.agents/` keep their Rust paths; they describe the past.

Not carried over and recorded as open: a Go port of two Rust tests (`startup_configuration_retries_under_the_same_command_id`, `cancelled_acquire_releases_inserted_admission`); the glibc 2.28 floor, which now applies only to the cgo voice helper (the Go `mj` is static), so the helper's Linux build runner decides it; whether repository settings require status checks named after `ci.yml` jobs (not visible in the tree; the owner must update them).

Acceptance for the milestone: `git ls-files '*.rs' 'Cargo.*'` prints nothing outside `go/internal/tui/testdata` (one test data file named `goldens.rs`); `git grep -n 'mj-core/\|mj-server/src\|cargo ' -- . ':!.agents' ':!go/**/*.go'` shows only historical mentions that were left on purpose, each explained in the commit; `go/scripts/build.sh` builds from a clean checkout; the check-in workflow, `go.yml`, both lanes and a release preflight are green on the commit after the deletion; `scripts/install.sh` installs a Go build into a scratch prefix.


## Concrete Steps

Work in a Git worktree of the repository and push to `origin/master` (`git push origin HEAD:master`; on rejection `git fetch origin && git merge origin/master`, never rebase or force). Commit each coherent piece; push in batches, because every push that touches `go/` starts an eighteen-job CI run.

Local checks that need no runner:

    node --test scripts/release-workflow.test.mjs scripts/linux-release.test.mjs scripts/daemon-image.test.mjs
    (cd npm && npm test)
    go/scripts/go-dev vet ./internal/controller ./internal/core ./internal/client
    go/scripts/go-dev test ./internal/controller -run 'Update|Switch|Release|Archive' -count=1
    go/scripts/package-release.sh --tag v<PackageVersion> --commit "$(git rev-parse HEAD)" --notices <dir> --out <dir>   # Linux host

The local gate, with the Rust archive of the last Rust release:

    gh release download v3.1.0 -p 'brokk-mjolnir-v3.1.0-x86_64-unknown-linux-gnu.tar.gz' -D <scratch>
    tar xzf ... ; tar xzf <new archive>
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID -u MJ_SESSION_BASH_ENV -u MJ_INSTANCE LC_ALL=C \
      python3 tests/e2e/implementation_switch.py --rust <rust dir> --go <go dir>

Expect the last line `PASS: the daemon and session moved from Rust to Go, and Rust could not take them back`. The new archive's version must be greater than 3.1.0 for this to be the real upgrade; a preflight tag such as v3.2.0 on a commit whose `PackageVersion` is 3.2.0 does that, and a same-version local build passes too because the build written last wins.

The preflight (publishes nothing):

    gh workflow run release.yml --ref master -f preflight_tag=v<version> -f preflight_commit=<40-hex HEAD of master>
    gh run watch <id>


## Validation and Acceptance

The plan is done when a preflight run of `release.yml` on master is green with only Go build jobs; its five archives match the table under Context and Orientation; the gate passes from the v3.1.0 Rust archive to the new Linux archive; `npm` packaging in the preflight succeeds from those archives; the daemon image built in the preflight contains a Go `mj` (`/opt/mjolnir/mj --version` prints `(go)`); a manual `nightly.yml` run shows the Go macOS and Windows lanes green; and `release.yml` and `nightly.yml` contain no `cargo build`, `cargo test` or crate publishing step (the `cargo release` version bump in the nightly is the recorded exception).

Publishing a real release is not part of this plan's validation; the owner asks for a release when they want one.


## Idempotence and Recovery

Every step edits files in the repository and can be repeated. A preflight run publishes nothing and can be dispatched again after each fix. The packaging script writes only under its `--out` directory. If a milestone must be backed out, revert its commits; the Rust jobs it removed are in Git history, and so is the Rust source after Milestone 5 (the last commit that has it is recorded in Progress when it lands). Never delete or edit a published release.


## Artifacts and Notes

The asset list of the last Rust release, for comparison (v3.1.0, fifteen assets): `daemon-image.txt`; five Rust archives and sidecars; `brokk-mjolnir-go-v3.1.0-linux-{amd64,arm64}.tar.gz` and sidecars.

The one-way gate's output on 2026-12-09, from bundles built at 7e0ec519c:

    the go build replaced the rust daemon 449292 with 451181
    the rust build still open in another terminal refused the store and left the go daemon 451181 running
    the session's worker runs the go build (452225)
    the rust build installed again refused the store and left the go daemon 451181 running
    PASS: the daemon and session moved from Rust to Go, and Rust could not take them back


## Interfaces and Dependencies

`go/scripts/package-release.sh --tag vX.Y.Z --commit <40-hex> --notices <dir> --out <dir>` builds the host operating system's archives into `<out>` under the canonical names and exits non-zero if `PackageVersion` differs from the tag, HEAD differs from the commit, or a self-check fails. `release.yml` uploads each as the artifact `archive-<triple>`.

`core.Implementation.PublishedFor(os, arch)` is true for the Go build on `linux` and `macos` with `x86_64` or `aarch64` and on `windows` with `x86_64`, and false for Rust. `releaseArchiveName(core.ImplementationGo, tag, platform)` returns `brokk-mjolnir-<tag>-<platform.rustTarget><ext>`.

`go.yml`, `go-macos.yml` and `go-windows.yml` accept `workflow_call` with an optional `commit` input and check out that commit.

Tools: Go 1.27.4 (from `go/go.mod`), Node for the script tests, Python 3 for the worker identity helper, `aarch64-linux-gnu-gcc` on the Linux runner, Xcode's clang on the macOS runner, MinGW gcc on the Windows runner.
