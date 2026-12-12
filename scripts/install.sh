#!/usr/bin/env bash
#
# Install `mj` from this checkout together with its dictation helper and the
# workers its sessions need: this machine's worker for local sessions, the
# static Linux workers for both architectures, which `mj` uploads to container
# and remote (SSH) targets, and the x64 Windows worker for Windows SSH
# machines. `mj` looks for them beside its own binary, the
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
#   MJOLNIR_INSTALL_DIR="$HOME/bin" scripts/install.sh
#
# The binaries go where the release installer (install.sh) puts them:
# MJOLNIR_INSTALL_DIR, else INSTALL_DIR, else ~/.local/bin. This script used
# to install into Cargo's bin directory (of CARGO_INSTALL_ROOT, else of
# CARGO_HOME, else of ~/.cargo), which usually comes earlier on PATH, so once
# the new binaries are in place it removes the ones it finds there: a copy
# left behind would keep running as `mj` in place of the build just installed.
#
# The installed build is this checkout's commit and is not a release: it
# prints the same `mj <version>` as the release of that version, names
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

bin_dir=${MJOLNIR_INSTALL_DIR:-${INSTALL_DIR:-$HOME/.local/bin}}
earlier_bin_dir="${CARGO_INSTALL_ROOT:-${CARGO_HOME:-$HOME/.cargo}}/bin"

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

# The release installer skips its download while the checksum it recorded for
# its last install is still there and `mj` starts. That record no longer
# describes what is installed.
rm -f "$HOME/.cache/mjolnir-installer/checksums/mj.sha256"

if [[ ! "$earlier_bin_dir" -ef "$bin_dir" ]]; then
  for name in "${built_names[@]}"; do
    earlier="$earlier_bin_dir/$name"
    if [[ -e "$earlier" || -L "$earlier" ]]; then
      rm -f "$earlier"
      echo "Removed $earlier, which an earlier install put there; $bin_dir has replaced it" >&2
    fi
  done
fi

# Say so when typing `mj` would not run what was just installed.
found=$(command -v mj || true)
if [[ -z "$found" ]]; then
  echo "$bin_dir is not on PATH. Add it to your shell profile: export PATH=\"$bin_dir:\$PATH\"" >&2
elif [[ ! "$found" -ef "$bin_dir/mj" ]]; then
  echo "\`mj\` on PATH is $found, not the build just installed. Remove it, or put $bin_dir earlier on PATH." >&2
fi

# The installed `mj` does not inherit the lock's descriptor.
"$bin_dir/mj" --version 9>&-
