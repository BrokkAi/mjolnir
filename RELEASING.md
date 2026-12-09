# Releasing Mjolnir

## Prepare a version

Install cargo-release once: `cargo install --locked cargo-release --version 1.1.5`.

From a clean checkout, run:

```sh
cargo release minor --workspace --execute
git push
```

Use `patch`, `major`, or an exact version instead of `minor` when appropriate.
The plugin updates the workspace version, internal dependency requirements,
and Cargo.lock, then creates one commit. Its pre-release hook
(`scripts/sync-go-version.sh`) gives the Go build's `PackageVersion` in
`go/internal/core/worker_build.go` the same version in that commit. Repository configuration disables
tagging, publishing, and automatic pushing during this preparation step.
Without `--execute`, it only previews the change.

There are no generated notices or copied package assets to update or commit.
Cargo includes the shared project LICENSE and README directly in source
packages. Runtime guides live in the controller crate that embeds them.

## Preflight without publishing

A preparation merge that must not publish carries `[release-preflight]` in its
merge-commit subject. The daemon image, session-base image, documentation, and
Nightly workflows all use that marker to keep the merge from publishing. Pushes
to a topic branch do not match those master publication triggers.

After the preparation merge, dispatch the release workflow with both the
proposed tag and the exact merged commit:

```sh
gh workflow run release.yml --ref master \
  -f preflight_tag=vX.Y.Z \
  -f preflight_commit=<prepared-commit>
```

A `preflight_tag` run executes CI, every platform build and archive assembly,
release notices, crate packaging, npm tarball generation and its Linux install
smoke test, and both daemon-image architectures. It uploads those results as
short-lived Actions artifacts and writes `release-preflight-vX.Y.Z` with the
exact commit. It does not create a tag or GitHub Release, push a container tag,
dispatch registry publishing, or send the Discord announcement. Re-run this
mode after any change to release inputs; the tag-triggered release below remains
the only publication trigger.

Exercise the production GitHub OIDC identities without uploading anything:

```sh
gh workflow run publish.yml --ref master \
  -f release_tag=vX.Y.Z -f release_commit=<prepared-commit> \
  -f publish=false -f authorization_only=true
gh workflow run publish-npm.yml --ref master \
  -f release_tag=vX.Y.Z -f release_commit=<prepared-commit> \
  -f publish=false -f authorization_only=true
```

The crates.io job exchanges GitHub OIDC for a temporary token and lists every
crate's trusted-publisher configuration. The npm job performs npm's per-package
OIDC token exchanges. Both artifacts identify the exact commit and record
`publication: false`; neither job packages or publishes a release.

Every platform archive contains `release-manifest.json`, which names the tag,
workspace version, exact Git commit, target triple, payload paths, SHA-256
digests and Unix modes. Preflight downloads every uploaded Actions artifact and
checks those manifests. A publishing run uploads a private draft, re-downloads
every draft asset and compares it byte-for-byte with the staged artifacts
before it can publish the release.

## Destinations and publishing identities

A release publishes:

- one GitHub Release with five platform archives, their SHA-256 sidecars and
  `daemon-image.txt`, which also becomes the latest-release update feed, plus
  the Go build's two Linux archives and their sidecars when it passed its
  checks (see "The Go build" below);
- all 34 publishable workspace crates on crates.io, in dependency order;
- the `@brokkai/mjolnir` npm wrapper after its four platform packages;
- the multi-architecture `ghcr.io/brokkai/mjolnir/daemon:<version>` image; and
- an updated `BrokkAi/homebrew-tap` formula through that repository's own
  scheduled workflow.

GitHub assets and the package manifest use the release repository's
`GITHUB_TOKEN`. Crates.io uses the `crates-io` environment with crates.io
Trusted Publishing and OIDC. npm uses the `npm-publish` environment with npm
Trusted Publishing, OIDC and provenance. The daemon image uses
`GITHUB_TOKEN` with `packages: write`. Homebrew uses the tap repository's own
`GITHUB_TOKEN`. The Discord announcement is optional and non-blocking. The
documentation site deploys separately from master path-filtered changes and is
not a release destination.

## Release the prepared commit

Tag the prepared commit with its version and push the tag:

```sh
git tag vX.Y.Z <prepared-commit>
git push origin vX.Y.Z
```

Use the configured upstream remote if it is not origin. The commit need not
be current master or merged into master, and it need not have a finished
branch CI run: the release workflow runs the full CI suite on the tagged
commit itself. Do not rerun CI locally just to release it. Never move a
published tag.

The tag is the publication trigger. GitHub Actions checks the version, runs
CI, builds the platform binaries in parallel, generates third-party notices
from the tagged dependency graph, and packages those notices in every release
archive. CI and the builds run side by side; archive assembly waits only for
the binaries and notices it needs. The GitHub Release is published only once
CI and every archive pass, followed by crates.io and npm publication. If CI
fails, nothing is published: cancel the run, commit the fix on top of the
release commit, delete the unpublished tag, and tag the fixed commit with the
same version. Existing environment approvals still apply. Prerelease tags create
GitHub prereleases and use npm's `next` channel; stable versions use `latest`.

A release request authorizes the normal tag push and publication. Registry
authorization is configured once, not audited again for every release.

## Add a published crate

Register a new workspace crate on crates.io before the commit that creates it
reaches master, because the nightly release publishes master and
`publish.yml` stops at the first crate it may not publish:

    scripts/register-crate.py brokk-mj-<name> --description "<one line>"

The script reserves the name with a `0.0.0` placeholder, adds the standard
owners, configures Trusted Publishing for `publish.yml`, and then restricts the
crate to Trusted Publishing. It needs a crates.io token with the scopes
`publish-new`, `change-owners` and `trusted-publishing`, and it is safe to run
again. Invited owners must accept at crates.io before they count; until then
the script reports them as pending. `--check` reports the state of a crate
without changing it. Then add the crate to the publication order in
`.github/workflows/publish.yml`.

## The Go build

Every release also builds the Go build of `mj` (`go/`) for Linux and
publishes `brokk-mjolnir-go-vX.Y.Z-linux-amd64.tar.gz` and
`brokk-mjolnir-go-vX.Y.Z-linux-arm64.tar.gz` with `.sha256` sidecars beside
the Rust archives. The names carry no Rust target triple on purpose: every
Rust updater and `install.sh` take the first `brokk-mjolnir-*` asset ending
in `-<triple>.tar.gz`, and must never take a Go archive. Go installs update
from these archives, and Settings > Advanced > Implementation switches an
install between the two builds.

`build-go-linux` builds them with `go/scripts/package-linux-release.sh`, and
`check-go-linux` runs `tests/e2e/implementation_switch.py` on the tag's two
x86_64 archives: one store's daemon and session move from the Rust build to
the Go build, and the Rust build, still open or installed again on top, must
then refuse the upgraded store and leave the Go daemon running (the move is
one way). The Go archives are published only when both pass.
Neither job decides the release: `publish-npm.yml` publishes only after a
successful run, so a Go failure leaves the run green, adds an error
annotation named "Go build not published" that says what failed, and the
release goes out without the Go archives. Go installs keep their version
until a release carries the Go build again; fix the cause on master for the
next release. A backfill never builds the Go archives.

## The desktop app

Every release also builds installers for the desktop client (`desktop/`) and
attaches them to the GitHub release: a macOS `.dmg` and `.zip` for both
architectures, a Windows installer, and a Linux AppImage and `.deb`, with the
`latest*.yml` manifests the installed app reads to update itself.

`release.yml` calls `desktop.yml` after the `release` job has published. No
job depends on it, so a desktop failure never blocks or unpublishes a release;
to try again, dispatch `desktop.yml` with the tag. The installer takes its
version from the tag, so `desktop/package.json` is not edited for a release. A
backfill or a nightly release does not build installers.

macOS builds are signed and notarized only when the repository has the secrets
`DESKTOP_MAC_CERTIFICATE`, `DESKTOP_MAC_CERTIFICATE_PASSWORD`,
`DESKTOP_APPLE_ID`, `DESKTOP_APPLE_APP_PASSWORD` and `DESKTOP_APPLE_TEAM_ID`.
Without them the macOS build is unsigned: the person has to allow its first
launch in System Settings, and it does not update itself.

## Nightly release

The scheduled run of `.github/workflows/nightly.yml` (05:41 UTC) releases
master when its macOS and Windows lanes both pass, master's CI passed on the
same change, and the latest release does not already contain it. It runs
`cargo release minor` as above on exactly the commit the lanes tested, tags
it, updates master with the version commit (merging it if master moved in
the meantime), and starts `release.yml` on the tag, so the result is an
ordinary release on every channel. Manual dispatches of `nightly.yml` never
release.

## Backfill a failed release

A tag whose release run failed stays unpublished. To publish it without
running CI, dispatch the release workflow on master:

```sh
gh workflow run release.yml --ref master -f backfill_tag=vX.Y.Z
```

The backfill checks each part of the release and produces only what is
missing. It reuses the artifacts of every completed release run of the tag at
the tag's commit: archives are published as they are, built binaries are
packaged, and only missing binaries are built. It reuses `daemon:<version>`
when that image was built from the tag's commit, builds it when it is absent,
and stops when it was built from another commit. It publishes the GitHub
release unless it is already published, and never marks it latest, so the
installers and the update check keep offering the newest release. It then
starts crates.io and npm publication, which skip versions already on the
registry; npm uses the `backfill` dist-tag so `latest` never moves back. There
is no Discord announcement.

Retry a failed backfill by rerunning its failed jobs, which keeps everything
that run already produced. Run backfills that must build macOS targets one at a
time, because the organization's macOS runners are shared and capped.

When the tag's own notices script is broken, add `-f notices_script_ref=<ref>`
to run the script from a commit that handles the tag's tree. Master's script
handled v2.78.0 and v2.79.0, the first tags that embed the React web UI;
earlier tags need their own script.

## Recovery and optional channels

Rerun failed workflow jobs for the same tag. Registry jobs skip versions already
published, so partial publication can resume without overwriting packages.
Manual `publish.yml` and `publish-npm.yml` runs support inspection with
`publish` disabled.

The Homebrew formula in `BrokkAi/homebrew-tap` updates and deploys on its own;
releases need no Homebrew step. Its wrapper exports `MJOLNIR_MANAGED_BY_HOMEBREW`, not
`MJOLNIR_NO_UPDATE_CHECK`. Discord announcement failures are warnings and do
not invalidate a release. The installer's SCRIPT_VERSION is independent of
the application version.
