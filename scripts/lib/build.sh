# Shared build logic for scripts/run.sh and scripts/install.sh. Source this
# file; do not execute it. Both scripts build every binary the same way, with
# go/scripts/build.sh, so they share Go's build cache and consecutive runs
# compile only what changed.
#
# What a build produces, all in one directory, which is where `mj` looks for
# its helpers (the layout of a release archive):
#   mj                                    the controller
#   mj-worker                             this machine's worker, for local sessions
#   mj-worker-x86_64-unknown-linux-musl   static Linux workers, which `mj` uploads
#   mj-worker-aarch64-unknown-linux-musl  to container and remote (SSH) targets
#   mj-worker-x86_64-pc-windows-msvc.exe  the worker `mj` uploads to a Windows
#                                         SSH machine
#   mj-voice-worker                       the dictation helper
# The main Go module is pure Go, so the Linux and Windows workers
# cross-compile on any host. The dictation helper is the one part that needs cgo and a C compiler
# (gcc, or clang on macOS). No worker for a remote Mac is built: that needs a
# release install, which bundles them.
#
# Build options are environment variables, read by go/scripts/build.sh:
#   MJ_GO_OPTIMIZE    1 (the default here) builds optimized, because these
#                     workers are uploaded to remote and container targets and
#                     run every session; 0 is the fast unoptimized build of an
#                     edit loop
#   MJ_BUILD_CHANNEL  passed through unchanged; unset, as from a checkout, the
#                     build is not a release: it names the `latest` daemon
#                     image and stages its own worker into containers
#
# Bash 3.2 on macOS cannot return arrays from a function, so these functions
# communicate through globals. Each function documents the globals it sets.
#
# The caller owns `set -euo pipefail` and sets `repo_root`.

# The static Linux workers, as <GOARCH>/<target triple>.
mj_linux_workers="amd64/x86_64-unknown-linux-musl arm64/aarch64-unknown-linux-musl"

# Refuse a build argument: there are none. The Cargo options the Rust scripts
# took are named, so an old command line fails with what replaces it instead
# of being ignored.
# Arguments: the script's name, then the arguments it was given before `--`.
mj_reject_build_arguments() {
  local script=$1
  shift
  [ "$#" -gt 0 ] || return 0
  case "$1" in
    --profile | --profile=* | --release | -r)
      echo "$script: $1 was a Cargo option and went with the Rust build. The Go build is optimized by default; set MJ_GO_OPTIMIZE=0 for the fast unoptimized one." >&2
      ;;
    --target-dir | --target-dir=*)
      echo "$script: $1 was a Cargo option and went with the Rust build. Go keeps compiled packages in its own cache (\`go env GOCACHE\`), and the binaries are written under go/bin." >&2
      ;;
    *)
      echo "$script: unexpected argument $1. Build options are environment variables (scripts/lib/build.sh lists them), and scripts/run.sh passes what follows \`--\` to mj." >&2
      ;;
  esac
  exit 2
}

# Take this checkout's build lock, waiting for another scripts/run.sh or
# scripts/install.sh to finish first.
#
# The builds of one checkout share files: go/scripts/build.sh rewrites the
# worker stamp it compiles in, and the binaries land in fixed places. Cargo
# used to serialize two builds on its target directory; this lock does it for
# Go. It is a kernel lock on a descriptor this shell holds, so it ends with
# the script however the script ends, and no stale lock file can block the
# next build. Bash cannot take such a lock itself and macOS has no flock(1),
# so Python, which go/scripts/build.sh needs anyway, takes it on the shared
# descriptor.
# Sets: file descriptor 9, which mj_unlock_builds closes.
mj_lock_builds() {
  local lock="$repo_root/go/bin/.source-build.lock"
  command -v python3 >/dev/null 2>&1 || {
    echo "python3 is needed to build Mjolnir (the build lock and the worker identity use it)" >&2
    exit 1
  }
  mkdir -p "$repo_root/go/bin"
  exec 9>>"$lock"
  if ! python3 -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_EX | fcntl.LOCK_NB)' 2>/dev/null; then
    echo "Another scripts/run.sh or scripts/install.sh is building in $repo_root; waiting for it to finish." >&2
    python3 -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_EX)'
  fi
}

# Release the build lock. Call it before starting anything that outlives the
# build, such as `mj`: a child inherits the descriptor and would hold the lock
# for as long as it runs.
mj_unlock_builds() {
  exec 9>&-
}

# Run go/scripts/build.sh for this build's settings.
# Arguments: the output directory, the commands to build, then GOOS and GOARCH
# for a cross-compiled build (omit both for this machine).
mj_go_build() {
  local output=$1 packages=$2
  if [ "$#" -ge 4 ]; then
    GOOS=$3 GOARCH=$4 MJ_GO_OUTPUT="$output" MJ_GO_PACKAGES="$packages" \
      MJ_GO_OPTIMIZE="${MJ_GO_OPTIMIZE:-1}" "$repo_root/go/scripts/build.sh"
  else
    # A GOOS or GOARCH left in the environment would build `mj` for another
    # machine; this build is run here.
    env -u GOOS -u GOARCH MJ_GO_OUTPUT="$output" MJ_GO_PACKAGES="$packages" \
      MJ_GO_OPTIMIZE="${MJ_GO_OPTIMIZE:-1}" "$repo_root/go/scripts/build.sh"
  fi
}

# Build every binary into one directory. Nothing is built in parallel: each
# go/scripts/build.sh run rewrites the shared worker stamp, and Go already
# uses every core.
# Arguments: the output directory. go/scripts/build.sh marks it as a
# development build directory (unless MJ_BUILD_CHANNEL is release), so an
# `mj` run from it refuses the default instance; a caller that installs the
# binaries copies them out of it.
# Sets: built_names, the file names built, companions first and `mj` last.
mj_build_all() {
  local output=$1 host_arch target goarch triple cross
  case "$(uname -s)" in
    Linux | Darwin) ;;
    *) echo "Builds support Linux and macOS hosts" >&2; exit 1 ;;
  esac
  command -v go >/dev/null 2>&1 || {
    echo "Go is needed to build Mjolnir; install the version go/go.mod names (https://go.dev/dl/)" >&2
    exit 1
  }
  case "$(uname -m)" in
    x86_64 | amd64) host_arch=amd64 ;;
    aarch64 | arm64) host_arch=arm64 ;;
    *) echo "Unsupported architecture: $(uname -m)" >&2; exit 1 ;;
  esac
  mkdir -p "$output"
  output=$(cd "$output" && pwd)
  built_names=(mj-worker)

  # The helper with a prerequisite outside Go goes first, so a missing C
  # compiler fails before the long builds.
  env -u GOOS -u GOARCH CGO_ENABLED=1 \
    go -C "$repo_root/go/voice-worker" build -buildvcs=true -trimpath -o "$output/mj-voice-worker" .

  mj_go_build "$output" "./cmd/mj ./cmd/mj-worker"

  # A cross-compiled worker is built in a directory of its own, because
  # go/scripts/build.sh names every worker `mj-worker`, and then renamed into
  # place.
  cross="$output/.cross-worker"
  rm -rf "$cross"
  for target in $mj_linux_workers; do
    goarch=${target%%/*}
    triple=${target#*/}
    if [ "$(uname -s)" = Linux ] && [ "$goarch" = "$host_arch" ]; then
      # This machine's worker is already the static Linux worker for its
      # architecture: the module is built without cgo.
      cp "$output/mj-worker" "$output/mj-worker-$triple.next"
      mv -f "$output/mj-worker-$triple.next" "$output/mj-worker-$triple"
    else
      mj_go_build "$cross" ./cmd/mj-worker linux "$goarch"
      mv -f "$cross/mj-worker" "$output/mj-worker-$triple"
    fi
    built_names+=("mj-worker-$triple")
  done
  # The Windows worker. Go names a Windows executable with `.exe`, and so
  # does `mj` when it looks for this worker beside itself.
  mj_go_build "$cross" ./cmd/mj-worker windows amd64
  mv -f "$cross/mj-worker.exe" "$output/mj-worker-x86_64-pc-windows-msvc.exe"
  built_names+=(mj-worker-x86_64-pc-windows-msvc.exe)
  rm -rf "$cross"
  built_names+=(mj-voice-worker mj)
}
