#!/usr/bin/env bash
# Set the version the next release carries. The version has one owner, the
# constant `PackageVersion` in go/internal/core/worker_build.go; this rewrites
# it and prints the new version on standard output, and nothing else there.
# It makes no commit: commit the change as "Release X.Y.Z" and tag that commit.
#
# Usage: scripts/bump-version.sh minor|patch|X.Y.Z[-PRERELEASE]
#
#   minor   X.Y.Z -> X.(Y+1).0
#   patch   X.Y.Z -> X.Y.(Z+1)
#   X.Y.Z   exactly that version, for a major version or a prerelease
#
# It needs only bash and sed, so the nightly workflow and a Mac run it alike.
set -euo pipefail

fail() {
	echo "bump-version.sh: $*" >&2
	exit 1
}
[[ $# -eq 1 ]] || fail "usage: bump-version.sh minor|patch|X.Y.Z[-PRERELEASE]"

file="$(cd "$(dirname "$0")/.." && pwd)/go/internal/core/worker_build.go"
pattern='^const PackageVersion = "\([^"]*\)"$'
[[ "$(grep -c "$pattern" "$file")" == 1 ]] || fail "$file must declare const PackageVersion exactly once"
current="$(sed -n "s/$pattern/\\1/p" "$file")"

case "$1" in
minor | patch)
	# A step from a prerelease has no single meaning; name the version instead.
	[[ "$current" =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)$ ]] ||
		fail "the current version $current is not X.Y.Z; pass the exact version to release"
	if [[ "$1" == minor ]]; then
		version="${BASH_REMATCH[1]}.$((BASH_REMATCH[2] + 1)).0"
	else
		version="${BASH_REMATCH[1]}.${BASH_REMATCH[2]}.$((BASH_REMATCH[3] + 1))"
	fi
	;;
*)
	# The same shape release.yml accepts in a tag.
	[[ "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$ ]] ||
		fail "not minor, patch or a version like 1.2.3 or 1.2.3-rc.1: $1"
	version="$1"
	;;
esac
[[ "$version" != "$current" ]] || fail "the version is already $version"

# Rewrite through a temporary file and copy it back, so the file keeps its
# mode, and so neither GNU nor BSD sed's in-place flag is needed.
updated="$(mktemp)"
trap 'rm -f "$updated"' EXIT
sed "s/$pattern/const PackageVersion = \"$version\"/" "$file" >"$updated"
cat "$updated" >"$file"
printf '%s\n' "$version"
