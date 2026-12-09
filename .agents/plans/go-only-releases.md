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
- [ ] Milestone 1: one packaging script builds the Go archives for all five targets under the canonical names, and the Go updater, `install.sh` and `install.ps1` use those names.
- [ ] Milestone 2: `release.yml` builds, gates and publishes only the Go build; the daemon image and the session base image are built from Go; crates.io publishing is removed from the release.
- [ ] Milestone 3: Go test lanes on macOS and Windows, and `nightly.yml` releases the Go build.
- [ ] Milestone 4: a preflight run of `release.yml` on master passes and its archives pass the gate against the v3.1.0 Rust archive.
- [ ] Milestone 5: the Rust source is deleted. Inventory first (what under the Rust crate directories is still read, and what references Rust paths), then one pass: move what is needed, delete the rest, replace `ci.yml` with Rust-free checks, fix every reference. Written out under Plan of Work once the inventory is in.


## Surprises & Discoveries

- Observation: a released Rust `mj` installs whatever is in the archive that carries its platform's name. It checks only the asset name, the `.sha256` sidecar, a non-empty `mj` (or `mj.exe`) and unique file names; it does not look at the manifest or at which build the files are.
  Evidence: `git show v3.1.0:mj-controller/src/controller/update.rs`, `release_archive_name` (lines 702-712), `stage_archive_binary` (1339-1372). Releases up to 3.0.0 match by suffix (`select_mj_asset`).
- Observation: a released Rust `mj` treats a newer release without its platform's archive as an error ("no mj archive found for target"), while a released Go `mj` (3.1.0) treats a release without `brokk-mjolnir-go-<tag>-linux-<arch>.tar.gz` as "nothing newer" and silently stays.
  Evidence: v3.1.0 `update.rs` 670-683; `go/internal/controller/controller_update.go` 851-857 at 7e0ec519c.
- Observation: since Decision Cards (#1889) the Go build's store is revision 189 and its relay protocol 112; Rust stops at 188 and 111. A Rust `mj` that meets a store the Go daemon has opened refuses it with "Mjolnir database schema 189 requires at least build schema 189 ...; this build supports 188" and leaves the Go daemon running.
  Evidence: local run of `tests/e2e/implementation_switch.py` on 2026-12-09 (commit 75a61e88f).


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
