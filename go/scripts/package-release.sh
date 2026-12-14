#!/usr/bin/env bash
# Build and package Mjolnir for a release, for the operating system this runs
# on:
#
#   Linux    <out>/brokk-mjolnir-<tag>-x86_64-unknown-linux-gnu.tar.gz
#            <out>/brokk-mjolnir-<tag>-aarch64-unknown-linux-gnu.tar.gz
#   macOS    <out>/brokk-mjolnir-<tag>-x86_64-apple-darwin.tar.gz
#            <out>/brokk-mjolnir-<tag>-aarch64-apple-darwin.tar.gz
#   Windows  <out>/brokk-mjolnir-<tag>-x86_64-pc-windows-msvc.zip
#
# each with a `.sha256` sidecar in `shasum -a 256` format. These are the names
# the Rust archives had, so every installed updater, the installers, npm and
# Homebrew take them without being changed. On Linux it also writes
# brokk-mjolnir-go-<tag>-linux-{amd64,arm64}.tar.gz, copies of the two Linux
# archives under the name the 3.1.0 Go build looks for; a later release drops
# them.
#
# Each archive holds one directory of the archive's name with `mj`, the
# `mj-voice-worker` dictation helper, the session workers
# (`mj-worker-<target triple>`: static Linux x86_64 and arm64, and outside
# Windows also macOS Intel and Apple silicon), on macOS and Windows the
# machine's own `mj-worker` for local sessions, README.md, LICENSE, licenses/
# and release-manifest.json. On Windows the programs end in `.exe`.
#
# Usage: go/scripts/package-release.sh --tag vX.Y.Z --commit <sha>
#          --notices <dir> --out <dir>
#
# --notices names the directory the release workflow's notices job writes; it
# must hold SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt, which covers the native
# libraries, the embedded web UI's font and npm packages and other standalone
# notices. The Go modules' notices are generated here, as
# licenses/THIRD_PARTY_GO_NOTICES.txt.
#
# It needs Go, Node.js, Python 3 (build.sh's worker identity) and a C compiler
# for the dictation helper, the one part that uses cgo: gcc and the other
# architecture's <arch>-linux-gnu-gcc on Linux, Xcode's clang on macOS, MinGW
# gcc on Windows, where the script runs under Git Bash. It is written for
# bash 3.2, which is what macOS has. The commit must be the checked-out HEAD
# and the Go PackageVersion must equal the tag, because the build identity and
# the update check both rely on them.
set -euo pipefail

usage() {
	echo "usage: $0 --tag vX.Y.Z --commit <sha> --notices <dir> --out <dir>" >&2
	exit 2
}
tag="" commit="" notices="" out=""
while (($#)); do
	case "$1" in
	--tag) tag="${2-}" ;;
	--commit) commit="${2-}" ;;
	--notices) notices="${2-}" ;;
	--out) out="${2-}" ;;
	*) usage ;;
	esac
	shift 2 || usage
done
[[ -n "$tag" && -n "$commit" && -n "$notices" && -n "$out" ]] || usage
say() {
	echo "package-release.sh: $*" >&2
}
fail() {
	say "$@"
	exit 1
}

go_dir="$(cd "$(dirname "$0")/.." && pwd)"
root="$(dirname "$go_dir")"
[[ -d "$notices" ]] || fail "$notices is not a directory"
notices="$(cd "$notices" && pwd)"
mkdir -p "$out"
out="$(cd "$out" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

host_os="$(go env GOHOSTOS)"
host_arch="$(go env GOHOSTARCH)"
if [[ "$host_os" == windows ]]; then
	# Go, Node.js and gcc are Windows programs. Git Bash rewrites /d/a/... in
	# their arguments but not everywhere a path can appear, so name every
	# directory the Windows way (D:/a/...), which bash accepts too.
	go_dir="$(cygpath -m "$go_dir")"
	root="$(cygpath -m "$root")"
	notices="$(cygpath -m "$notices")"
	out="$(cygpath -m "$out")"
	work="$(cygpath -m "$work")"
fi

release_tag='^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'
[[ "$tag" =~ $release_tag ]] || fail "not a release tag: $tag"
[[ "$(git -C "$root" rev-parse HEAD)" == "$commit" ]] || fail "HEAD is not $commit"
version="$(sed -n 's/^const PackageVersion = "\(.*\)"$/\1/p' "$go_dir/internal/core/worker_build.go")"
[[ "$version" == "${tag#v}" ]] ||
	fail "the Go PackageVersion is $version, not ${tag#v}; the release commit must set it to the tag's version"
release_image="$(sed -n 's/^const ContainerImageRepository = "\(.*\)"$/\1/p' "$go_dir/internal/core/config.go")"
[[ -n "$release_image" ]] || fail "cannot read ContainerImageRepository from $go_dir/internal/core/config.go"
release_image="$release_image:$version"
[[ -s "$notices/SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt" ]] ||
	fail "$notices has no SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt"

# What this host packages: <goos>/<goarch>/<target triple> for each archive
# and for each session worker the archives carry. The main module is pure Go,
# so every worker cross-compiles here; an archive is built on its own
# operating system because the dictation helper needs that system's C
# compiler and because the finished `mj` is run below.
linux_workers="linux/amd64/x86_64-unknown-linux-musl linux/arm64/aarch64-unknown-linux-musl"
darwin_workers="darwin/amd64/x86_64-apple-darwin darwin/arm64/aarch64-apple-darwin"
case "$host_os" in
linux)
	archives="linux/amd64/x86_64-unknown-linux-gnu linux/arm64/aarch64-unknown-linux-gnu"
	worker_targets="$linux_workers $darwin_workers"
	;;
darwin)
	archives="darwin/amd64/x86_64-apple-darwin darwin/arm64/aarch64-apple-darwin"
	worker_targets="$linux_workers $darwin_workers"
	;;
windows)
	# A Windows bundle carries the Linux workers for containers and SSH
	# targets and its own Windows worker for local sessions, but no macOS
	# worker, as the Rust archive did not.
	archives="windows/amd64/x86_64-pc-windows-msvc"
	worker_targets="$linux_workers windows/amd64/x86_64-pc-windows-msvc"
	;;
*) fail "no release archive is built on $host_os" ;;
esac

export MJ_BUILD_CHANNEL=release

# build <goos> <goarch> <command> <destination>: one command of the main
# module with the release identity build.sh stamps, built outside go/bin so
# a developer's own build there is left alone.
build() {
	local built="$work/build/$3"
	if [[ "$1" == windows ]]; then
		built="$built.exe"
	fi
	say "building $3 for $1/$2"
	GOOS="$1" GOARCH="$2" MJ_GO_PACKAGES="./cmd/$3" MJ_GO_OUTPUT="$work/build" "$go_dir/scripts/build.sh"
	mv "$built" "$4"
}

# check <file> <goos> <goarch>: the binary is for that platform and was
# built from the release commit.
check() {
	local info
	info="$(go version -m "$1")"
	grep -qx $'\tbuild\tGOOS='"$2" <<<"$info" || fail "$1 is not built for $2"
	grep -qx $'\tbuild\tGOARCH='"$3" <<<"$info" || fail "$1 is not built for $3"
	grep -qx $'\tbuild\tvcs.revision='"$commit" <<<"$info" || fail "$1 is not built from $commit"
}

# check_release_identity <mj>: ask the built mj which release channel and
# daemon image the linker stamped. -trimpath leaves -ldflags out of the build
# information, so go version -m cannot report them; asking the binary also
# catches a shell that changed the quoted linker flags before Go received them.
check_release_identity() {
	local info image expected_image
	info="$("$1" build-info | tr -d '\r')" || fail "$1 could not report its build info"
	grep -qx 'channel=release' <<<"$info" || fail "$1 is not a release build"
	image="$(sed -n 's/^image=//p' <<<"$info")"
	expected_image="$release_image"
	if [[ -n "${MJ_DAEMON_IMAGE-}" ]]; then
		expected_image="$MJ_DAEMON_IMAGE"
	fi
	[[ "$image" == "$expected_image" ]] ||
		fail "$1 names daemon image '$image', not '$expected_image'"
	[[ "$image" == *":$version" ]] ||
		fail "$1 does not name the daemon image of $version"
}

# worker_stamp <file>: the build identity stamped into a session worker,
# <version>+<worker input digest>, which is how `mj` recognises the worker it
# stages. A worker built without build.sh's overlay carries none.
worker_stamp() {
	local found
	found="$(LC_ALL=C grep -a -o -E "MJ-WORKER-BUILD:${version//./[.]}[+][0-9a-f]{40}" "$1" | sort -u)" || true
	[[ -n "$found" && "$found" != *$'\n'* ]] || fail "$1 does not carry one worker stamp of $version"
	printf '%s' "${found#MJ-WORKER-BUILD:}"
}

# sidecar <archive>: <out>/<archive>.sha256, as `shasum -a 256` writes it.
# macOS has no sha256sum, and Git Bash's marks the name with `*`.
sha256_hex='^[0-9a-f]{64}$'
sidecar() {
	local sum
	if command -v sha256sum >/dev/null 2>&1; then
		sum="$(sha256sum "$out/$1")"
	else
		sum="$(shasum -a 256 "$out/$1")"
	fi
	sum="${sum%% *}"
	[[ "$sum" =~ $sha256_hex ]] || fail "cannot hash $out/$1"
	printf '%s  %s\n' "$sum" "$1" >"$out/$1.sha256"
}

# Every worker is built once and copied into each archive. They must all
# carry the same identity, whichever platform they are for.
workers="$work/workers"
mkdir -p "$workers"
worker_build=""
for target in $worker_targets; do
	IFS=/ read -r goos goarch triple <<<"$target"
	build "$goos" "$goarch" mj-worker "$workers/mj-worker-$triple"
	check "$workers/mj-worker-$triple" "$goos" "$goarch"
	stamp="$(worker_stamp "$workers/mj-worker-$triple")"
	[[ -z "$worker_build" || "$stamp" == "$worker_build" ]] ||
		fail "mj-worker-$triple is build $stamp, the others $worker_build"
	worker_build="$stamp"
done

self_checked=false
for target in $archives; do
	IFS=/ read -r goos goarch triple <<<"$target"
	name="brokk-mjolnir-$tag-$triple"
	bundle="$work/$name"
	mkdir -p "$bundle/licenses"
	exe=""
	if [[ "$goos" == windows ]]; then
		exe=".exe"
	fi

	build "$goos" "$goarch" mj "$bundle/mj$exe"
	check "$bundle/mj$exe" "$goos" "$goarch"

	# The dictation helper records through miniaudio, which needs cgo; it
	# loads the system's audio library at run time, so no audio headers are
	# needed to build it.
	case "$goos" in
	linux)
		cc=gcc
		if [[ "$goarch" != "$host_arch" ]]; then
			cc=x86_64-linux-gnu-gcc
			if [[ "$goarch" == arm64 ]]; then
				cc=aarch64-linux-gnu-gcc
			fi
		fi
		;;
	darwin)
		# One clang builds for both Macs.
		cc="clang -arch x86_64"
		if [[ "$goarch" == arm64 ]]; then
			cc="clang -arch arm64"
		fi
		;;
	windows) cc=gcc ;;
	esac
	command -v "${cc%% *}" >/dev/null || fail "${cc%% *} is needed to build mj-voice-worker for $goos/$goarch"
	say "building mj-voice-worker for $goos/$goarch"
	CGO_ENABLED=1 GOOS="$goos" GOARCH="$goarch" CC="$cc" \
		go -C "$go_dir/voice-worker" build -buildvcs=true -trimpath -o "$bundle/mj-voice-worker$exe" .
	check "$bundle/mj-voice-worker$exe" "$goos" "$goarch"

	for worker in "$workers"/mj-worker-*; do
		case "$worker" in
		# A Windows worker runs only on its own machine, as mj-worker.exe
		# below; no other target takes it.
		*-pc-windows-msvc) ;;
		*) cp "$worker" "$bundle/" ;;
		esac
	done
	# Local bare sessions on the Mac and on Windows run the machine's own.
	case "$goos" in
	darwin) cp "$workers/mj-worker-$triple" "$bundle/mj-worker" ;;
	windows) cp "$workers/mj-worker-$triple" "$bundle/mj-worker.exe" ;;
	esac
	# Windows has no execute bit; the controller marks a worker executable
	# when it stages it on the Linux target.
	if [[ "$goos" != windows ]]; then
		chmod 0755 "$bundle/mj" "$bundle/mj-voice-worker" "$bundle"/mj-worker*
	fi
	cp "$root/README.md" "$root/LICENSE" "$bundle/"
	cp "$root/licenses/SOURCE.md" "$root/licenses/OFL-1.1.md" \
		"$notices/SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt" "$bundle/licenses/"
	cp -R "$root/licenses/native" "$bundle/licenses/"
	(cd "$go_dir" && go run ./scripts/notices "Third-party notices for Mjolnir $tag ($triple)" \
		"$bundle/mj$exe" "$bundle/mj-voice-worker$exe" "$bundle"/mj-worker*) >"$bundle/licenses/THIRD_PARTY_GO_NOTICES.txt"

	# The archive for this machine must start, report the tag's version and
	# carry a worker that reports the stamped identity. The x64 Windows build
	# also runs on Windows on ARM. An archive for another architecture was
	# checked by its build information above.
	if [[ "$goos" == windows || "$goarch" == "$host_arch" ]]; then
		reported="$("$bundle/mj$exe" --version)"
		reported=${reported%$'\r'}
		[[ "$reported" == "mj $version" ]] || fail "mj --version printed '$reported', not 'mj $version'"
		# Check the release identity on the runnable archive. Cross-compiled
		# archives cannot run on this host; build.sh stamps every archive with
		# the same linker flags and environment.
		check_release_identity "$bundle/mj$exe"
		native=""
		case "$goos" in
		linux) native="$bundle/mj-worker-${triple%-gnu}-musl" ;;
		darwin) native="$bundle/mj-worker" ;;
		windows) native="$bundle/mj-worker.exe" ;;
		esac
		reported="$("$native" worker build-id)"
		reported=${reported%$'\r'}
		[[ "$reported" == "$worker_build" ]] || fail "$native reports build '$reported', not $worker_build"
		self_checked=true
	fi

	node "$root/scripts/write-release-manifest.mjs" \
		--directory "$bundle" --tag "$tag" --commit "$commit" --target "$triple"
	if [[ "$goos" == windows ]]; then
		(cd "$go_dir" && go run ./scripts/zipdir "$out/$name.zip" "$work" "$name")
		sidecar "$name.zip"
	else
		# COPYFILE_DISABLE keeps macOS tar from adding a `._name` entry for
		# each file that has extended attributes.
		COPYFILE_DISABLE=1 tar -C "$work" -czf "$out/$name.tar.gz" "$name"
		sidecar "$name.tar.gz"
	fi
	if [[ "$goos" == linux ]]; then
		legacy="brokk-mjolnir-go-$tag-linux-$goarch.tar.gz"
		cp "$out/$name.tar.gz" "$out/$legacy"
		sidecar "$legacy"
	fi
done
$self_checked || fail "no archive is for this machine ($host_os/$host_arch), so none was run"
ls -l "$out"
