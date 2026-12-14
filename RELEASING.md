# Releasing Mjolnir

Mjolnir is released as the Go build under `go/`, for Linux (x86_64, arm64),
macOS (Intel, Apple silicon) and Windows (x64). `.github/workflows/release.yml`
builds, checks and publishes a release; nothing is built on a maintainer's
machine.

## Prepare a version

The version has one owner: the constant `PackageVersion` in
`go/internal/core/worker_build.go`. From a clean checkout, run:

```sh
version="$(scripts/bump-version.sh minor)"
git commit -m "Release $version" go/internal/core/worker_build.go
git push
```

Use `patch` instead of `minor`, or an exact version such as `4.0.0` or
`4.0.0-rc.1`, when appropriate. The script rewrites the constant and prints the
new version; it makes no commit and no tag. There is nothing else to update:
no lock file carries the version, and the third-party notices are generated
during the release, not committed.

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

A `preflight_tag` run executes everything a release does short of publishing:
the checks under "What gates a release", the three build jobs and their five
archives, the release notices, npm tarball generation and its Linux install
smoke test, and both daemon-image architectures. It uploads those results as
short-lived Actions artifacts and writes `release-preflight-vX.Y.Z` with the
exact commit. It does not create a tag or GitHub Release, push a container tag,
dispatch registry publishing, or send the Discord announcement. Re-run this
mode after any change to release inputs; the tag-triggered release below remains
the only publication trigger.

Exercise the production npm OIDC identity without uploading anything:

```sh
gh workflow run publish-npm.yml --ref master \
  -f release_tag=vX.Y.Z -f release_commit=<prepared-commit> \
  -f publish=false -f authorization_only=true
```

The job performs npm's per-package OIDC token exchanges. Its artifact
identifies the exact commit and records `publication: false`; it neither
packages nor publishes.

## What a release builds

Three jobs, one for each operating system, run
`go/scripts/package-release.sh` on a `ubuntu-latest`, a `macos-latest` and a
`windows-latest` runner. `mj` and the session workers are pure Go and
cross-compile; only the dictation helper `mj-voice-worker` needs the runner's C
compiler. Each job packages every target of its system:

| Archive | Built on | Binaries |
| --- | --- | --- |
| `brokk-mjolnir-vX.Y.Z-x86_64-unknown-linux-gnu.tar.gz` | Linux | `mj`, `mj-voice-worker`, four `mj-worker-<triple>` |
| `brokk-mjolnir-vX.Y.Z-aarch64-unknown-linux-gnu.tar.gz` | Linux | the same |
| `brokk-mjolnir-vX.Y.Z-x86_64-apple-darwin.tar.gz` | macOS | the same, and `mj-worker` |
| `brokk-mjolnir-vX.Y.Z-aarch64-apple-darwin.tar.gz` | macOS | the same, and `mj-worker` |
| `brokk-mjolnir-vX.Y.Z-x86_64-pc-windows-msvc.zip` | Windows | `mj.exe`, `mj-voice-worker.exe`, the two Linux `mj-worker-<triple>`, and `mj-worker.exe` |

The four session workers are `mj-worker-x86_64-unknown-linux-musl`,
`mj-worker-aarch64-unknown-linux-musl`, `mj-worker-x86_64-apple-darwin` and
`mj-worker-aarch64-apple-darwin`; `mj-worker` on macOS and `mj-worker.exe` on
Windows are the machine's own worker for local sessions. Every archive has one
top-level directory named like the archive, with `README.md`, `LICENSE`,
`licenses/` and `release-manifest.json`, and a `.sha256` sidecar beside it.
The manifest names
the tag, version, exact Git commit, target triple, payload paths, SHA-256
digests and Unix modes. The archives are not signed or notarized; the
installers and the update check clear the macOS quarantine attribute.

`licenses/` carries two generated reports. `THIRD_PARTY_GO_NOTICES.txt` is
written by each build job from the binaries it linked (`go/scripts/notices`):
the license files of the Go standard library and of every Go module in them.
`SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt` is written once per release by
`scripts/generate-supplemental-third-party-notices.mjs` and covers what Go
module metadata cannot see: the embedded web UI's font and npm packages, and
what Mjolnir downloads at run time. That script fails when the embedded fonts,
the web packages' licenses or the pinned ONNX Runtime change, until someone
reviews the change.

The release job downloads every staged archive, in a preflight too, and
refuses anything but exactly the files listed under "Destinations" with
matching checksums. A publishing run then uploads a private draft,
re-downloads every draft asset and compares it byte-for-byte with the staged
file before it can publish the release.

## What gates a release

The GitHub Release is published only when all of these pass on the tagged
commit:

- `go.yml`: the Go build's static checks and its whole test suite under the
  race detector, on Linux;
- `go-macos.yml` and `go-windows.yml`: the Go build's tests on a Mac and on
  Windows, and the Windows installer's tests;
- `checks.yml`: the tests of the release, image, installer and source-checkout
  scripts and of npm packaging, the web viewer's tests, and the reliability
  smoke, which drives a built `mj` and then installs one with
  `scripts/install.sh`;
- the three build jobs and the daemon image build; and
- the upgrade from 3.1.0, below.

### The upgrade from 3.1.0

Every install of a Rust release (3.1.0 and earlier) finds a new release through
its ordinary update check and installs the archive that carries its platform's
name. That archive is now the Go build, so the job
`upgrade-from-3-1-0` ("Upgrade from 3.1.0") proves the move before anything is
published. It downloads the x86_64 Linux archive of v3.1.0, the last release
that carries a Rust build, and runs
`tests/e2e/implementation_switch.py` from it to the new x86_64 Linux archive:
on one store, the new build takes over the Rust daemon and its running session,
and the Rust build, still open or installed again on top, must then refuse the
upgraded store and leave the new daemon running. The move is one way. The Rust
side stays pinned to v3.1.0, because every later release is the Go build.

To run it by hand against a preflight's archive:

```sh
gh release download v3.1.0 -p 'brokk-mjolnir-v3.1.0-x86_64-unknown-linux-gnu.tar.gz' -D rust
tar xzf rust/brokk-mjolnir-v3.1.0-x86_64-unknown-linux-gnu.tar.gz -C rust
tar xzf brokk-mjolnir-vX.Y.Z-x86_64-unknown-linux-gnu.tar.gz
python3 tests/e2e/implementation_switch.py \
  --rust rust/brokk-mjolnir-v3.1.0-x86_64-unknown-linux-gnu \
  --go brokk-mjolnir-vX.Y.Z-x86_64-unknown-linux-gnu
```

## Destinations and publishing identities

A release publishes:

- one GitHub Release with fifteen assets and the desktop installers (see
  "The desktop app"), which also becomes the
  latest-release update feed: the five archives above and their SHA-256
  sidecars; `daemon-image.txt`; and, for the two Linux archives, a
  byte-identical copy under the name `brokk-mjolnir-go-vX.Y.Z-linux-amd64.tar.gz`
  or `-linux-arm64.tar.gz` with its own sidecar. Go installs of 3.1.0 look for
  their update only under those names; an install of this release or a later
  one looks for the archive named for its platform, so a later release can
  drop the copies;
- the `@brokkai/mjolnir` npm wrapper after its four platform packages, built
  from the four `.tar.gz` archives;
- the multi-architecture `ghcr.io/brokkai/mjolnir/daemon:<version>` image,
  built from the same commit by `publish-daemon-image.yml`; and
- an updated `BrokkAi/homebrew-tap` formula through that repository's own
  scheduled workflow, which reads the same four non-Windows archive names.

`install.sh` and `install.ps1` install the latest release's archive for the
machine they run on.

crates.io is no longer a channel: cargo cannot install a Go program. The
crates stay at 3.1.0, and a machine that installed with `cargo install` moves
to the Go build by running the installer.

GitHub assets use the release repository's `GITHUB_TOKEN`. npm uses the
`npm-publish` environment with npm Trusted Publishing, OIDC and provenance.
The daemon image uses `GITHUB_TOKEN` with `packages: write`. Homebrew uses the
tap repository's own `GITHUB_TOKEN`. The Discord announcement is optional and
non-blocking. The documentation site deploys separately from master
path-filtered changes and is not a release destination.

## Release the prepared commit

Tag the prepared commit with its version and push the tag:

```sh
git tag vX.Y.Z <prepared-commit>
git push origin vX.Y.Z
```

Use the configured upstream remote if it is not origin. The commit need not
be current master or merged into master, and it need not have a finished
branch CI run: the release workflow runs every check on the tagged commit
itself. Do not rerun them locally just to release it. Never move a published
tag.

The tag is the publication trigger. GitHub Actions checks that the tag names
the commit's `PackageVersion`, then runs the checks, the three build jobs and
the daemon image build side by side; the upgrade from 3.1.0 starts as
soon as the Linux archives exist. The GitHub Release is published only once everything
under "What gates a release" has passed, followed by npm publication. If
anything fails, nothing is published: cancel the run, commit the fix on top of
the release commit, delete the unpublished tag, and tag the fixed commit with
the same version. Existing environment approvals still apply. Prerelease tags
create GitHub prereleases and use npm's `next` channel; stable versions use
`latest`.

A release request authorizes the normal tag push and publication. Registry
authorization is configured once, not audited again for every release.

## The desktop app

Every release also builds installers for the desktop client (`desktop/`) and
attaches them to the GitHub release: a macOS `.dmg` and `.zip` for both
architectures, a Windows installer, and a Linux AppImage and `.deb`, with the
`latest*.yml` manifests the installed app reads to update itself.

`release.yml` calls `desktop.yml` for the Linux and Windows installers beside
the build jobs. The macOS installers come from the release's one macOS job,
which also runs the Mac tests and packages the Mac archives, so a release holds
one macOS runner. The `release` job attaches the installers while the release is still a draft: a published
release is immutable and takes no more assets (v3.2.0 has no installers for
that reason). A desktop packaging failure does not block a release; the
release is then published without installers and cannot be given them
afterwards, so the next release is the fix. Dispatching `desktop.yml` with a
tag builds the Linux and Windows installers as run artifacts only. The installer takes its
version from the tag, so `desktop/package.json` is not edited for a release. A
backfill does not build installers.

macOS builds are signed and notarized only when the repository has the secrets
`DESKTOP_MAC_CERTIFICATE`, `DESKTOP_MAC_CERTIFICATE_PASSWORD`,
`DESKTOP_APPLE_ID`, `DESKTOP_APPLE_APP_PASSWORD` and `DESKTOP_APPLE_TEAM_ID`.
Without them the macOS build is unsigned: the person has to allow its first
launch in System Settings, and it does not update itself.

## Nightly release

The scheduled run of `.github/workflows/nightly.yml` (05:41 UTC) runs the Go
build's macOS and Windows lanes (`go-macos.yml`, `go-windows.yml`) on master.
It releases master when both pass, the check-in workflows `go.yml` and
`checks.yml` passed for that commit, and the latest release does not already
contain it: it runs `scripts/bump-version.sh
minor` on exactly the commit the lanes tested, commits the result as
"Release X.Y.Z", tags it, updates master with the version commit (merging it
if master moved in the meantime), and starts `release.yml` on the tag, so the
result is an ordinary release on every channel. Manual dispatches of
`nightly.yml` never release.

## Backfill a failed release

A tag whose release run failed stays unpublished. To publish it without
running the checks again, dispatch the release workflow on master:

```sh
gh workflow run release.yml --ref master -f backfill_tag=vX.Y.Z
```

The backfill checks each part of the release and produces only what is
missing. It reuses the artifacts of every completed release run of the tag at
the tag's commit: an operating system whose archives all exist is published
as it is, and one that lacks an archive is built again by its build job, with
the earlier run's notices when they exist. It reuses `daemon:<version>` when
that image was built from the tag's commit, builds it when it is absent, and
stops when it was built from another commit. The upgrade from 3.1.0 runs on
the archives it is about to publish, reused or not, and a failure stops the
backfill. It publishes the GitHub release unless it is already published, and
never marks it latest, so the installers and the update check keep offering
the newest release. It then starts npm publication, which skips versions
already on the registry and uses the `backfill` dist-tag so `latest` never
moves back. There is no Discord announcement.

A backfill builds with the tag's own packaging script, so it can complete only
a tag of the Go-only release line. A tag from before it cannot be backfilled:
its archives are a Rust build, which the upgrade from 3.1.0 refuses.

Retry a failed backfill by rerunning its failed jobs, which keeps everything
that run already produced. Run backfills that must build macOS targets one at a
time, because the organization's macOS runners are shared and capped.

## Recovery and optional channels

Rerun failed workflow jobs for the same tag. The npm job skips versions already
published, so partial publication can resume without overwriting packages.
Manual `publish-npm.yml` runs support inspection with `publish` disabled.

The Homebrew formula in `BrokkAi/homebrew-tap` updates and deploys on its own;
releases need no Homebrew step. Its wrapper exports `MJOLNIR_MANAGED_BY_HOMEBREW`, not
`MJOLNIR_NO_UPDATE_CHECK`. Discord announcement failures are warnings and do
not invalidate a release. The installer's SCRIPT_VERSION is independent of
the application version.
