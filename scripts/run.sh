#!/usr/bin/env bash
#
# Rebuild `mj`, its workers and the dictation helper into go/bin, then run
# `mj` from there. Local sessions use this machine's worker, container and
# remote (SSH) sessions the static Linux workers, and Windows SSH machines the
# Windows worker, so all of them are rebuilt: a fresh controller beside an old
# worker would run old code.
#
# Application arguments follow `--`, e.g.
#   scripts/run.sh -- login
#   scripts/run.sh -- daemon status
# Nothing may precede `--`; build options are environment variables
# (scripts/lib/build.sh lists them). The build is optimized by default,
# because these workers are uploaded to remote and container targets;
# `MJ_GO_OPTIMIZE=0 scripts/run.sh -- ...` trades that for build speed.
#
# scripts/install.sh builds the same binaries the same way through
# scripts/lib/build.sh, with the same default, so the two scripts share Go's
# build cache.
#
# go/bin is a development build directory (go/scripts/build.sh marks it), so
# the binaries refuse to start, replace, stop, or migrate the default
# instance. Select an isolated one:
#   scripts/run.sh -- --instance dev
#
# A daemon running this build stays attached. If the build replaced the
# executable since the daemon started, the first daemon connection gracefully
# replaces it; detached session workers remain active and reconnect.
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
# Empty-array expansions here also support macOS Bash 3.2 with nounset.
mj_reject_build_arguments scripts/run.sh ${build_args[@]+"${build_args[@]}"}

mj_lock_builds
mj_build_all "$repo_root/go/bin"
# `mj` and the daemon it starts outlive this script and must not hold the lock.
mj_unlock_builds

export MJ_DEV_RESTART_STALE_DAEMON=1
export MJ_VOICE_WORKER="$repo_root/go/bin/mj-voice-worker"
exec "$repo_root/go/bin/mj" ${app_args[@]+"${app_args[@]}"}
