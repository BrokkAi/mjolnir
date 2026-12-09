#!/usr/bin/env bash
# Build the Go port's binaries into go/bin. The marker directory tells the
# binaries they are a development build, so they refuse to start, replace,
# stop or migrate the default instance (see EnsureMayControlStore).
#
# It also stamps the build identity, the Go form of mj-build-id/build.rs and
# the image half of mj-core/build.rs. Go records the commit and its time
# itself (vcs.revision and vcs.time, with -buildvcs=true so a checkout whose
# status Go cannot read fails here instead of building without them). This
# script passes the rest with -ldflags -X, and the worker stamp, whose NUL
# bytes no command-line argument can carry, by replacing
# cmd/mj-worker/stamp.go through -overlay.
#
# Environment, as for the Rust build:
#   MJ_BUILD_REVISION     full commit of a source tree without Git
#   MJ_BUILD_COMMIT_TIME  that commit's Unix time (git log -1 --format=%ct)
#   MJ_WORKER_INPUTS_ID   40-digit worker input digest, overriding Git's
#   MJ_BUILD_CHANNEL      "release" for a release build
#   MJ_GO_OPTIMIZE        set to 1 for an optimized build with full DWARF,
#                         even when MJ_BUILD_CHANNEL is not "release"
#   MJ_DAEMON_IMAGE       the daemon image the build names, overriding the channel
#   MJ_GO_PACKAGES        the commands to build, space-separated (default
#                         ./cmd/...); GOOS and GOARCH select the platform as
#                         for any go build, so a release cross-compiles a
#                         session worker with MJ_GO_PACKAGES=./cmd/mj-worker
#   MJ_GO_OUTPUT          the directory the executables go to (default go/bin).
#                         A development build marks it as development like
#                         go/bin; a release build written elsewhere is what
#                         gets packaged, so it is not marked
#
# Test-harness aid, with no Rust counterpart:
#   MJ_BUILD_EXECUTABLE_TIME_FROM  a file whose modification time the built
#     executables take. A build's identity includes its executable's file time
#     (client.ThisBuild), so with the revision, commit time and worker inputs
#     of a Rust reference build and that build's `mj` here, go/bin/mj is the
#     same build as a daemon the Rust `mj` started: it uses that daemon and
#     never tries to replace it. Never set it for a build anyone installs.
set -euo pipefail
if [[ -n "${MJ_BUILD_EXECUTABLE_TIME_FROM+set}" ]]; then
	# Relative to the caller's directory, before the script changes it.
	[[ -f "$MJ_BUILD_EXECUTABLE_TIME_FROM" ]] || {
		echo "build.sh: MJ_BUILD_EXECUTABLE_TIME_FROM must name an existing file" >&2
		exit 1
	}
	executable_time_from="$(realpath "$MJ_BUILD_EXECUTABLE_TIME_FROM")"
fi
if [[ -n "${MJ_GO_OUTPUT-}" ]]; then
	mkdir -p "$MJ_GO_OUTPUT"
	output="$(cd "$MJ_GO_OUTPUT" && pwd)"
fi
cd "$(dirname "$0")/.."
mkdir -p bin/.mj-development-build
output="${output:-$PWD/bin}"
if [[ "${MJ_BUILD_CHANNEL-}" != release ]]; then
	mkdir -p "$output/.mj-development-build"
fi

buildid=github.com/BrokkAi/mjolnir/go/internal/buildid
core=github.com/BrokkAi/mjolnir/go/internal/core
# The worker identity helper, relative to go/.
worker_inputs_helper=../mj-core/worker_build_inputs.py

fail() {
	echo "build.sh: $*" >&2
	exit 1
}

# Git Bash, MSYS and Cygwin name files as /d/a/..., which the shell turns
# into a Windows path in a program's arguments but not inside a file the
# program reads.
windows_shell=false
case "$(uname -s)" in MINGW* | MSYS* | CYGWIN*) windows_shell=true ;; esac

trim() { # trim <text>: without leading and trailing whitespace, as Rust's str::trim
	local text="$1"
	text="${text#"${text%%[![:space:]]*}"}"
	printf '%s' "${text%"${text##*[![:space:]]}"}"
}

full_digest() { # full_digest <value> <message>: the value in lower case, or fail
	[[ "$1" =~ ^[0-9a-fA-F]{40}$ ]] || fail "$2"
	printf '%s' "$1" | tr 'A-F' 'a-f'
}

go_constant() { # go_constant <name> <file>: a string constant declared in Go source
	local value
	value="$(sed -n "s/^const $1 = \"\\(.*\\)\"\$/\\1/p" "$2")"
	[[ -n "$value" ]] || fail "cannot read $1 from $2"
	printf '%s' "$value"
}

version="$(go_constant PackageVersion internal/core/worker_build.go)"
in_git=false
if git rev-parse --verify --quiet 'HEAD^{commit}' >/dev/null 2>&1; then
	in_git=true
fi

ldflags=()
# The revision: Go reads vcs.revision unless a source tree without Git names
# its commit.
if [[ -n "${MJ_BUILD_REVISION+set}" ]]; then
	revision="$(full_digest "$MJ_BUILD_REVISION" "MJ_BUILD_REVISION must be a full 40-character Git commit")"
	ldflags+=("-X '$buildid.buildRevision=$revision'")
elif ! $in_git; then
	fail "worker build identity needs Git; for a source archive set MJ_BUILD_REVISION to its full Git commit"
fi

# The commit time: Go reads vcs.time, which belongs to HEAD. A named
# revision's time is looked up by its hash, so it is that commit's or
# unknown, never another commit's.
if [[ -n "${MJ_BUILD_COMMIT_TIME+set}" ]]; then
	commit_time="$(trim "$MJ_BUILD_COMMIT_TIME")"
	[[ "$commit_time" =~ ^[+-]?[0-9]+$ ]] ||
		fail "MJ_BUILD_COMMIT_TIME must be the commit's Unix time in seconds"
	ldflags+=("-X '$buildid.buildCommitTime=${commit_time#+}'")
elif [[ -n "${MJ_BUILD_REVISION+set}" ]] && $in_git; then
	if commit_time="$(git show -s --format=%ct "$revision^{commit}" </dev/null 2>/dev/null)"; then
		ldflags+=("-X '$buildid.buildCommitTime=$(trim "$commit_time")'")
	fi
fi

# The worker input digest: a digest of the committed Git objects of the paths
# in worker-build-inputs.txt, which are what the Go worker is built from, so
# a commit that changes only the CLI, the dashboard or the daemon leaves the
# worker's identity alone and the daemon keeps its running workers.
# Uncommitted changes are not reflected, matching the revision. The helper
# is the Rust build's (mj-build-id/build.rs runs it for mj-core's list), so
# one program decides both identities. Without Git the commit stands in.
if [[ -n "${MJ_WORKER_INPUTS_ID+set}" ]]; then
	worker_inputs="$(full_digest "$(trim "$MJ_WORKER_INPUTS_ID")" "worker input identity must be a full 40-character digest")"
elif $in_git; then
	python=python3
	if $windows_shell; then
		python=python
	fi
	worker_inputs="$("$python" "$worker_inputs_helper" --package-root . \
		--fallback-revision "${revision:-$(git rev-parse --verify 'HEAD^{commit}')}")" ||
		fail "cannot compute the worker input identity"
	worker_inputs="$(full_digest "$(trim "$worker_inputs")" "worker input identity must be a full 40-character digest")"
else
	worker_inputs="$revision"
fi
ldflags+=("-X '$buildid.workerInputsID=$worker_inputs'")

# A release names its own version's daemon image; keep this one rule for
# both the image and whether that image carries this build's worker.
release=false
if [[ "${MJ_BUILD_CHANNEL-}" == release ]]; then
	release=true
	ldflags+=("-X '$buildid.buildChannel=release'")
fi
if [[ -n "${MJ_DAEMON_IMAGE+set}" ]]; then
	[[ "$MJ_DAEMON_IMAGE" != *"'"* ]] || fail "MJ_DAEMON_IMAGE cannot contain a quote"
	ldflags+=("-X '$core.ReleaseContainerImage=$MJ_DAEMON_IMAGE'")
elif $release; then
	repository="$(go_constant ContainerImageRepository internal/core/config.go)"
	ldflags+=("-X '$core.ReleaseContainerImage=$repository:$version'")
fi

# The worker stamp, as one literal in the executable.
json_string() { # json_string <text>: the text as a JSON string
	local text="${1//\\/\\\\}"
	printf '"%s"' "${text//\"/\\\"}"
}
stamp=bin/.mj-build-stamp
mkdir -p "$stamp"
cat >"$stamp/stamp.go" <<EOF
// Generated by go/scripts/build.sh: the worker stamp of this build.

package main

const workerBuildStampLiteral = "\\x00MJ-WORKER-BUILD:$version+$worker_inputs\\x00"
EOF
# Go reads the overlay's paths itself, so on Windows they must be Windows
# paths (D:/a/...): written as /d/a/..., Go takes them for paths on the
# current drive, matches no source file and builds a worker without its stamp.
here="$PWD"
if $windows_shell; then
	here="$(cygpath -m "$PWD")"
fi
printf '{"Replace":{%s:%s}}\n' \
	"$(json_string "$here/cmd/mj-worker/stamp.go")" \
	"$(json_string "$here/$stamp/stamp.go")" >"$stamp/overlay.json"

# mj and mj-worker are pure Go. The optional mj-voice-worker sidecar needs cgo
# (malgo) and lives in its own module, go/voice-worker; build it separately with
#   go -C voice-worker build -o ../bin/mj-voice-worker .
build_flags=(-buildvcs=true -overlay "$stamp/overlay.json")
optimize=false
if $release || [[ "${MJ_GO_OPTIMIZE-}" == 1 ]]; then
	optimize=true
fi
if ! $optimize; then
	build_flags+=(-gcflags="all=-N -l -dwarf=false")
	ldflags+=(-w)
fi
read -r -a packages <<<"${MJ_GO_PACKAGES:-./cmd/...}"
build_flags+=(-ldflags "${ldflags[*]}" -o "$output/" "${packages[@]}")
if $optimize; then
	CGO_ENABLED=0 go build "${build_flags[@]}"
else
	CGO_ENABLED=0 GOGC="${GOGC:-400}" go build "${build_flags[@]}"
fi

if [[ -n "${executable_time_from-}" ]]; then
	for command in cmd/*/; do
		if [[ -f "$output/$(basename "$command")" ]]; then
			touch -r "$executable_time_from" "$output/$(basename "$command")"
		fi
	done
fi
