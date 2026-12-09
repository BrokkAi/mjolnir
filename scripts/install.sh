#!/usr/bin/env bash
#
# Install `mj` from this checkout together with its dictation helper and the
# workers its sessions need: this machine's worker for local sessions, and the
# static Linux workers for both architectures, which `mj` uploads to container
# and remote (SSH) targets. `mj` looks for them beside its own binary, the
# layout the release archives use.
#
# Everything is built first, in go/bin/.source-install, so a failed build
# leaves the existing installation alone. The binaries are built exactly as
# scripts/run.sh builds them, through the shared scripts/lib/build.sh, so the
# two scripts share Go's build cache. Both default to an optimized build,
# because the installed worker runs every session. There are no arguments;
# build options are environment variables (scripts/lib/build.sh lists them).
# For example:
#   scripts/install.sh
#   MJ_GO_OPTIMIZE=0 scripts/install.sh
#   CARGO_INSTALL_ROOT="$HOME/.local" scripts/install.sh
#
# The binaries go where they went when this script installed with Cargo, so
# an existing checkout install is replaced rather than shadowed by a second
# copy elsewhere on PATH: the bin directory of CARGO_INSTALL_ROOT, else of
# CARGO_HOME, else of ~/.cargo.
#
# The installed build is this checkout's commit and is not a release: it
# prints the same `mj <version> (go)` as the release of that version, names
# the `latest` daemon image and stages its own worker into containers. It is
# not a development build either, which only a binary beside a
# `.mj-development-build` marker is: it starts, replaces and migrates the
# default instance like any installed `mj`, and the next `mj` started
# replaces a running daemon of an older build.
#
# No worker for a remote Mac is installed; such a target needs the release
# installer, whose archive bundles them.
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repo_root"
. "$repo_root/scripts/lib/build.sh"

mj_reject_build_arguments scripts/install.sh "$@"

install_root=${CARGO_INSTALL_ROOT:-${CARGO_HOME:-$HOME/.cargo}}
bin_dir="$install_root/bin"

# The lock covers the build and the copy, so two installs from this checkout
# never interleave their files. It is held until this script exits, which is
# also when the staging directory is removed, so no other build can be using
# that directory by then.
mj_lock_builds
stage="$repo_root/go/bin/.source-install"
rm -rf "$stage"
trap 'rm -rf "$stage"' EXIT
mj_build_all "$stage"

# Replace each binary by rename, so the copy never writes into an executable
# that a running session still uses. Companion binaries are installed before
# `mj`, so a concurrent invocation never starts the new controller beside an
# older worker.
mkdir -p "$bin_dir"
for name in "${built_names[@]}"; do
  destination="$bin_dir/$name"
  cp "$stage/$name" "$destination.next"
  chmod 755 "$destination.next"
  mv -f "$destination.next" "$destination"
  echo "Installed $destination" >&2
done

# The installed `mj` does not inherit the lock's descriptor.
"$bin_dir/mj" --version 9>&-
