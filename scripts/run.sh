#!/usr/bin/env bash
#
# Rebuild native and portable workers and the dictation helper, then run `mj`.
# Local sessions prefer the native worker, so rebuilding only the portable
# worker can leave localhost running old code even with a fresh controller.
# mj, the voice worker, and native worker share target/; the portable Linux
# worker builds in parallel in target/worker, under the same profile.
# macOS uses its local container engine to build the portable Linux worker.
#
# Cargo arguments precede `--`; application arguments follow it, e.g.
#   scripts/run.sh -- login
#   scripts/run.sh --profile dev -- daemon status
# The profile applies to every binary, so the profiles the daemon compares
# still match. Release is the default, because these workers are uploaded to
# remote and container targets; `--profile dev` trades that for link speed.
#
# scripts/install.sh builds the same binaries the same way through
# scripts/lib/build.sh, with the same default, so the two scripts reuse each
# other's Cargo artifacts as long as their profiles match.
#
# The binaries run from the Cargo target directory, so they refuse to start,
# replace, stop, or migrate the default instance. Select an isolated one:
#   scripts/run.sh -- --instance dev
#
# On Linux and macOS, a daemon running this host build stays attached.
# If Cargo replaced the executable since the daemon started, the first daemon
# connection gracefully replaces it; detached session workers remain active and
# reconnect.
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repo_root"
. "$repo_root/scripts/lib/build.sh"

build_args=()
app_args=()
while [ "$#" -gt 0 ]; do
  if [ "$1" = -- ]; then
    shift
    app_args=("$@")
    break
  fi
  build_args+=("$1")
  shift
done
# Match the run's profile so the daemon finds a current sibling: it looks for
# the musl worker beside the controller under the same profile directory.
# Empty-array expansions here also support macOS Bash 3.2 with nounset.
mj_parse_cargo_args ${build_args[@]+"${build_args[@]}"}

mj_build_all

export MJ_DEV_RESTART_STALE_DAEMON=1
export MJ_VOICE_WORKER="$built_voice_worker"
exec "$built_mj" ${app_args[@]+"${app_args[@]}"}
