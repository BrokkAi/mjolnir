#!/usr/bin/env bash
# Build the daemon image from this checkout: `mj` and the session worker
# compiled from the same commit. The image's build stage cannot see Git, so
# this computes the identity go/scripts/build.sh would read from it, exactly as
# the publish workflow does, and passes it as build arguments.
#
# usage: build-daemon-image.sh docker-or-podman [tag] [extra build arguments...]
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# The one program that decides a worker's identity, for every build of it.
worker_inputs_helper="$repo_root/go/scripts/worker_build_inputs.py"
engine=${1:?usage: build-daemon-image.sh docker-or-podman [tag] [build arguments...]}
shift
tag=${1:-localhost/mjolnir/daemon:dev}
shift || true

revision=${MJ_BUILD_REVISION:-$(git -C "$repo_root" rev-parse HEAD)}
commit_time=${MJ_BUILD_COMMIT_TIME:-$(git -C "$repo_root" show -s --format=%ct "$revision^{commit}")}
inputs=$(python3 "$worker_inputs_helper" --package-root "$repo_root/go" --fallback-revision "$revision")
version=$(node "$repo_root/scripts/package-version.mjs")
worker_build="$version+$inputs"
# The identity covers committed inputs only, like every other worker build.
# shellcheck disable=SC2046 # the list is one repository path per line
if ! git -C "$repo_root" diff --quiet HEAD -- $(grep -v '^#' "$repo_root/go/worker-build-inputs.txt"); then
  echo "warning: uncommitted worker changes are built but not reflected in worker build $worker_build" >&2
fi

"$engine" build \
  --file "$repo_root/containers/Containerfile.daemon" \
  --tag "$tag" \
  --build-arg "MJ_BUILD_REVISION=$revision" \
  --build-arg "MJ_BUILD_COMMIT_TIME=$commit_time" \
  --build-arg "MJ_WORKER_INPUTS_ID=$inputs" \
  --build-arg "MJ_WORKER_BUILD_ID=$worker_build" \
  "$@" \
  "$repo_root"
printf '%s\n' "$worker_build"
