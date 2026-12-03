#!/usr/bin/env bash
#
# Install `mj` from this checkout together with its dictation helper and the
# portable worker that container and remote (SSH) sessions need.
#
# `cargo install --path mj-cli` installs only the controller. Managed targets
# then fail with "no Linux worker", because the controller looks for a static
# musl worker named `mj-worker-<target-triple>` beside its own binary, the
# layout the release archives use. This script builds the workers first, so a
# failed worker build leaves the existing installation alone, then installs
# `mj` and places the helpers beside it. Both hosts get a native worker for
# local sessions. On macOS, Docker or Podman builds the portable Linux worker.
#
# The binaries are built exactly as scripts/run.sh builds them, through the
# shared scripts/lib/build.sh, so the two scripts reuse each other's artifacts:
# `mj`, the dictation helper, and the native worker in `target/`, and the portable
# Linux worker in parallel in `target/worker`, all under one profile. Both default
# to release, because the installed worker is uploaded to remote and container
# targets. A profile flag applies to every binary; other arguments reach the
# `cargo build` for the native binaries, which share a target directory. For example:
#   scripts/install.sh
#   scripts/install.sh --profile dev
#   CARGO_INSTALL_ROOT="$HOME/.local" scripts/install.sh
#
# Cargo's install root receives the binaries: CARGO_INSTALL_ROOT, else
# CARGO_HOME, else ~/.cargo, with executables in its bin directory.
#
# Only the Linux worker for the host (or the container engine's) architecture
# is built. Targets on another architecture need the release installer, which
# bundles both.
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repo_root"
. "$repo_root/scripts/lib/build.sh"

install_root=${CARGO_INSTALL_ROOT:-${CARGO_HOME:-$HOME/.cargo}}
bin_dir="$install_root/bin"

# Match the profile across every binary, so the daemon finds workers built the
# same way as the controller.
mj_parse_cargo_args "$@"

mj_build_all
# Install companion binaries before replacing `mj` so a concurrent invocation
# never starts the new controller beside an older worker.
sources=("$built_native_worker")
names=(mj-worker)
if [ -n "$built_portable_worker" ]; then
  sources+=("$built_portable_worker")
  names+=("mj-worker-$built_portable_triple")
fi
sources+=("$built_voice_worker" "$built_mj")
names+=(mj-voice-worker mj)

# Replace each binary by rename, so the copy never writes into an executable
# that a running session still uses.
mkdir -p "$bin_dir"
for index in "${!sources[@]}"; do
  destination="$bin_dir/${names[$index]}"
  cp "${sources[$index]}" "$destination.next"
  chmod 755 "$destination.next"
  mv -f "$destination.next" "$destination"
  echo "Installed $destination" >&2
done

"$bin_dir/mj" --version
