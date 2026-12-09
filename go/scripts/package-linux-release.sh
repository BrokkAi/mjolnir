#!/usr/bin/env bash
# Build and package the Go build of Mjolnir for a Linux release:
#
#   <out>/brokk-mjolnir-go-<tag>-linux-amd64.tar.gz (+ .sha256)
#   <out>/brokk-mjolnir-go-<tag>-linux-arm64.tar.gz (+ .sha256)
#
# Each archive holds one directory of the same name with `mj`, the
# `mj-voice-worker` dictation helper, the four session workers the Rust
# archives also carry (`mj-worker-<target triple>`: static Linux x86_64 and
# arm64, macOS Intel and Apple silicon), README.md, LICENSE, licenses/ and
# release-manifest.json. The names carry no Rust target triple on purpose:
# Rust updaters take the first `brokk-mjolnir-*` asset ending in
# `-<triple>.tar.gz`, and must never take a Go archive.
#
# Usage: go/scripts/package-linux-release.sh --tag vX.Y.Z --commit <sha>
#          --notices <dir> --out <dir>
#
# --notices names the directory the release workflow's notices job writes:
# SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt covers the native libraries, the
# embedded web UI's font and npm packages and other standalone notices, which
# the Go build embeds too; THIRD_PARTY_LICENSES.html covers the Rust crates,
# and is kept because licenses/SOURCE.md, shared by every archive, names it.
# The Go modules' notices are generated here, as THIRD_PARTY_GO_NOTICES.txt.
#
# It needs Go, Node.js, gcc, and aarch64-linux-gnu-gcc for the arm64 voice
# helper, which is the one part that uses cgo. The commit must be the
# checked-out HEAD and the Go PackageVersion must equal the tag, because the
# build identity and the update check both rely on them.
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
fail() {
	echo "package-linux-release.sh: $*" >&2
	exit 1
}

go_dir="$(cd "$(dirname "$0")/.." && pwd)"
root="$(dirname "$go_dir")"
notices="$(cd "$notices" && pwd)"
mkdir -p "$out"
out="$(cd "$out" && pwd)"

[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || fail "not a release tag: $tag"
[[ "$(git -C "$root" rev-parse HEAD)" == "$commit" ]] || fail "HEAD is not $commit"
version="$(sed -n 's/^const PackageVersion = "\(.*\)"$/\1/p' "$go_dir/internal/core/worker_build.go")"
[[ "$version" == "${tag#v}" ]] ||
	fail "the Go PackageVersion is $version, not ${tag#v}; prepare the release with cargo release, whose hook runs scripts/sync-go-version.sh"
for file in THIRD_PARTY_LICENSES.html SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt; do
	[[ -s "$notices/$file" ]] || fail "$notices has no $file"
done

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export MJ_BUILD_CHANNEL=release

# build <goos> <goarch> <command> <destination>: one command of the main
# module with the release identity build.sh stamps, built outside go/bin so
# a developer's own build there is left alone.
build() {
	echo "package-linux-release.sh: building $3 for $1/$2" >&2
	GOOS="$1" GOARCH="$2" MJ_GO_PACKAGES="./cmd/$3" MJ_GO_OUTPUT="$work/build" "$go_dir/scripts/build.sh"
	mv "$work/build/$3" "$4"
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

workers="$work/workers"
mkdir -p "$workers"
for target in linux/amd64/x86_64-unknown-linux-musl linux/arm64/aarch64-unknown-linux-musl \
	darwin/amd64/x86_64-apple-darwin darwin/arm64/aarch64-apple-darwin; do
	IFS=/ read -r goos goarch triple <<<"$target"
	build "$goos" "$goarch" mj-worker "$workers/mj-worker-$triple"
	check "$workers/mj-worker-$triple" "$goos" "$goarch"
done

licenses="$work/licenses"
mkdir -p "$licenses"
for goarch in amd64 arm64; do
	name="brokk-mjolnir-go-$tag-linux-$goarch"
	bundle="$work/$name"
	mkdir -p "$bundle/licenses"
	build linux "$goarch" mj "$bundle/mj"
	check "$bundle/mj" linux "$goarch"

	# The dictation helper records through miniaudio, which needs cgo; it
	# loads ALSA at run time, so no audio headers are needed to build it.
	case "$goarch" in
	amd64) cc=gcc ;;
	arm64) cc=aarch64-linux-gnu-gcc ;;
	esac
	command -v "$cc" >/dev/null || fail "$cc is needed to build mj-voice-worker for $goarch"
	echo "package-linux-release.sh: building mj-voice-worker for linux/$goarch" >&2
	CGO_ENABLED=1 GOOS=linux GOARCH="$goarch" CC="$cc" \
		go -C "$go_dir/voice-worker" build -buildvcs=true -o "$bundle/mj-voice-worker" .
	check "$bundle/mj-voice-worker" linux "$goarch"

	cp "$workers"/mj-worker-* "$bundle/"
	chmod 0755 "$bundle/mj" "$bundle/mj-voice-worker" "$bundle"/mj-worker-*
	cp "$root/README.md" "$root/LICENSE" "$bundle/"
	cp "$root/licenses/SOURCE.md" "$root/licenses/OFL-1.1.md" \
		"$notices/THIRD_PARTY_LICENSES.html" "$notices/SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt" "$bundle/licenses/"
	cp -R "$root/licenses/native" "$bundle/licenses/"
	(cd "$go_dir" && go run ./scripts/notices "Third-party notices for the Go build of Mjolnir $tag (linux/$goarch)" \
		"$bundle/mj" "$bundle/mj-voice-worker" "$bundle"/mj-worker-*) >"$bundle/licenses/THIRD_PARTY_GO_NOTICES.txt"

	node "$root/scripts/write-release-manifest.mjs" \
		--directory "$bundle" --tag "$tag" --commit "$commit" --target "go-linux-$goarch"
	tar -C "$work" -czf "$out/$name.tar.gz" "$name"
	(cd "$out" && sha256sum "$name.tar.gz" >"$name.tar.gz.sha256")
done

# The host's own archive must start and report the tag's version; the other
# architecture was checked by its build information above.
host="$(go env GOARCH)"
if [[ "$(go env GOOS)" == linux ]]; then
	reported="$("$work/brokk-mjolnir-go-$tag-linux-$host/mj" --version)"
	[[ "$reported" == "mj ${tag#v} (go)" ]] || fail "mj --version printed '$reported', not 'mj ${tag#v} (go)'"
	worker_build="$("$workers/mj-worker-$([[ $host == amd64 ]] && echo x86_64 || echo aarch64)-unknown-linux-musl" worker build-id)"
	[[ "$worker_build" == "${tag#v}+"* ]] || fail "the worker reports build $worker_build, not ${tag#v}"
fi
ls -l "$out"
