# Shared Cargo build logic for scripts/run.sh and scripts/install.sh. Source
# this file; do not execute it. Both scripts must build every binary the same
# way, or each script's artifacts invalidate the other's and consecutive runs
# recompile the whole workspace. The host invocation builds mj, the voice
# worker, and native worker together in target/; the portable Linux worker
# builds in parallel in target/worker.
#
# Bash 3.2 on macOS cannot return arrays from a function, so these functions
# communicate through globals, and empty-array expansions stay guarded for
# `set -u`. Each function documents the globals it sets.
#
# The caller owns `set -euo pipefail` and the working directory.

# Read the caller's Cargo arguments and settle the profile every binary uses.
# Release is the default: these scripts produce the worker that gets uploaded
# to remote and container targets, where an unoptimized binary costs both
# transfer size and session speed. Pass `--profile dev` for a fast edit loop.
# Sets: cargo_args (the caller's arguments, plus the default profile when they
# chose none, for builds that take every argument), profile_args (the profile
# alone, for builds that take nothing else), profile_dir (the directory Cargo
# writes that profile into).
mj_parse_cargo_args() {
  cargo_args=("$@")
  profile_args=(--release)
  profile_dir=release
  custom_target_dir=""
  local chosen=0
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --release|-r)
        chosen=1
        ;;
      --profile)
        if [ "$#" -lt 2 ]; then
          echo "--profile needs a value" >&2
          exit 2
        fi
        shift
        mj_select_profile "$1"
        chosen=1
        ;;
      --target-dir)
        if [ "$#" -lt 2 ]; then
          echo "--target-dir needs a value" >&2
          exit 2
        fi
        shift
        custom_target_dir=$1
        ;;
      --target-dir=*) custom_target_dir=${1#--target-dir=} ;;
      --profile=*)
        mj_select_profile "${1#--profile=}"
        chosen=1
        ;;
    esac
    shift
  done
  portable_target_dir="${custom_target_dir:-${CARGO_TARGET_DIR:-target}}/worker"
  # Cargo rejects two profile flags, so only supply the one the caller omitted.
  if [ "$chosen" = 0 ]; then
    cargo_args+=("${profile_args[@]}")
  fi
}

# Record a named profile. Cargo names the dev profile's directory `debug`.
mj_select_profile() {
  profile_args=(--profile "$1")
  if [ "$1" = dev ]; then
    profile_dir=debug
  else
    profile_dir=$1
  fi
}

# Resolve the static Linux worker target for this host.
# Sets: triple. Exits when the architecture or the rustup target is unavailable.
mj_host_musl_triple() {
  local arch
  case "$(uname -m)" in
    x86_64 | amd64) arch=x86_64 ;;
    aarch64 | arm64) arch=aarch64 ;;
    *)
      echo "Unsupported Linux architecture: $(uname -m)" >&2
      exit 1
      ;;
  esac
  triple="${arch}-unknown-linux-musl"
  if ! rustup target list --installed 2>/dev/null | grep -qx "$triple"; then
    echo "The $triple target is not installed. Run: rustup target add $triple" >&2
    exit 1
  fi
}

# Find a container engine that can build a Linux worker on a macOS host.
# Sets: engine, empty when neither Docker nor Podman is running.
mj_container_engine() {
  local candidate
  engine=""
  for candidate in docker podman; do
    if command -v "$candidate" >/dev/null 2>&1 && "$candidate" info >/dev/null 2>&1; then
      engine="$candidate"
      return 0
    fi
  done
}

# Build one or more binaries in a single Cargo invocation and print the path
# Cargo reports for each, one per line, in the order the pairs were given.
# Arguments: package binary [package binary ...] -- [cargo arguments].
# One invocation matters when the binaries share a target directory: Cargo
# locks each output layout for the whole build, so two invocations there run
# one after the other and each compiles the shared crates again.
mj_build_executables() {
  local packages=() binaries=()
  while [ "$#" -gt 0 ] && [ "$1" != -- ]; do
    if [ "$#" -lt 2 ]; then
      echo "mj_build_executables needs package and binary pairs" >&2
      exit 2
    fi
    packages+=("$1")
    binaries+=("$2")
    shift 2
  done
  if [ "$#" -gt 0 ]; then
    shift
  fi
  local selection=() index
  for index in "${!packages[@]}"; do
    selection+=(-p "${packages[$index]}" --bin "${binaries[$index]}")
  done
  cargo build --locked "${selection[@]}" "$@" --message-format=json-render-diagnostics |
  node --input-type=module -e '
    import { readFileSync } from "node:fs";
    const artifacts = readFileSync(0, "utf8").split("\n").filter(Boolean).map(line => JSON.parse(line));
    const lines = process.argv.slice(1).map(binary => {
      const paths = new Set(artifacts.filter(item => item.reason === "compiler-artifact" &&
        item.target?.name === binary && item.target.kind.includes("bin") && item.executable).map(item => item.executable));
      if (paths.size !== 1) throw new Error(`Cargo did not report exactly one ${binary} executable`);
      return [...paths][0];
    });
    process.stdout.write(lines.join("\n") + "\n");
  ' "${binaries[@]}"
}

# Build one binary and print the path Cargo reports for it, so the caller does
# not have to reconstruct profile and target directory names.
mj_build_executable() {
  local package=$1 binary=$2
  shift 2
  mj_build_executables "$package" "$binary" -- "$@"
}

# Build the portable worker separately from the host binaries.
mj_build_portable_worker() {
  mj_build_executable brokk-mj-worker mj-worker \
    --target-dir "$portable_target_dir" --target "$1" \
    ${profile_args[@]+"${profile_args[@]}"}
}

# Resolve prerequisites before starting either build, then wait for both.
# Sets built_voice_worker, built_mj, built_native_worker, and portable globals.
mj_build_all() {
  local platform build_output host_pid will_build_portable=0
  local build_pids=()
  platform=$(uname -s)
  case "$platform" in
    Linux)
      mj_host_musl_triple
      will_build_portable=1
      ;;
    Darwin)
      mj_container_engine
      if [ -n "$engine" ]; then
        will_build_portable=1
      fi
      ;;
    *) echo "Builds support Linux and macOS hosts" >&2; exit 1 ;;
  esac
  build_output=$(mktemp -d)
  mj_build_executables brokk-mj-voice-worker mj-voice-worker \
    brokk-mjolnir mj brokk-mj-worker mj-worker -- \
    ${cargo_args[@]+"${cargo_args[@]}"} >"$build_output/host" &
  host_pid=$!
  build_pids=("$host_pid")
  # Let mbx establish its managed target symlink before creating target/worker.
  if [ "$will_build_portable" = 1 ] && [ -z "$custom_target_dir" ] && [ -z "${CARGO_TARGET_DIR:-}" ] && [ ! -e target ] && [ ! -L target ]; then
    while [ ! -e target ] && [ ! -L target ] && kill -0 "$host_pid" 2>/dev/null; do
      sleep 0.05
    done
    # If the host build exited without creating ./target, wait on it first so a
    # host failure does not create a stray local target/worker, while a build
    # redirected by Cargo config still proceeds to the portable worker.
    if [ ! -e target ] && [ ! -L target ]; then
      if ! mj_wait_builds "$host_pid"; then
        rm -rf "$build_output"
        exit 1
      fi
      build_pids=()
    fi
  fi
  case "$platform" in
    Linux)
      mj_build_portable_worker "$triple" >"$build_output/portable" &
      build_pids+=("$!")
      ;;
    Darwin)
      if [ -n "$engine" ]; then
        "$repo_root/scripts/build-linux-worker.sh" "$engine" ${profile_args[@]+"${profile_args[@]}"} >"$build_output/linux-triple" &
        build_pids+=("$!")
      else
        echo "No running Docker or Podman engine; continuing with the native worker for local sessions only." >&2
      fi
      ;;
  esac
  if [ "${#build_pids[@]}" -gt 0 ] && ! mj_wait_builds "${build_pids[@]}"; then
    rm -rf "$build_output"
    exit 1
  fi
  built_voice_worker=$(sed -n 1p "$build_output/host")
  built_mj=$(sed -n 2p "$build_output/host")
  built_native_worker=$(sed -n 3p "$build_output/host")
  built_portable_triple=""
  built_portable_worker=""
  case "$platform" in
    Linux)
      built_portable_triple=$triple
      built_portable_worker=$(cat "$build_output/portable") ;;
    Darwin)
      if [ -n "$engine" ]; then
        built_portable_triple=$(cat "$build_output/linux-triple")
        built_portable_worker="target/worker/$built_portable_triple/$profile_dir/mj-worker"
      fi ;;
  esac
  rm -rf "$build_output"
}

# Wait for background builds started with `&`, then fail if any of them did.
# Every build is waited for, so a failure never leaves a Cargo process running
# behind the caller's error.
mj_wait_builds() {
  local failed=0 pid
  for pid in "$@"; do
    wait "$pid" || failed=1
  done
  if [ "$failed" = 1 ]; then
    echo "A build failed; see the Cargo output above." >&2
    return 1
  fi
}
