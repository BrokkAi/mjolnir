#!/usr/bin/env bash
# Give the Go build (go/internal/core/worker_build.go, `const PackageVersion`)
# the release version, so a Go archive reports the version of its tag and its
# update check compares like the Rust build's.
#
# cargo-release runs this as release.toml's pre-release-hook, once per
# workspace package, with NEW_VERSION, WORKSPACE_ROOT and DRY_RUN set. The
# rewrite is idempotent, and cargo-release commits it in the one release
# commit with the Cargo versions. Run it by hand with the version as its
# argument.
set -euo pipefail

version="${1:-${NEW_VERSION:-}}"
if [[ -z "$version" ]]; then
	echo "sync-go-version.sh: pass the version, or run it as cargo-release's hook" >&2
	exit 1
fi
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
	echo "sync-go-version.sh: not a release version: $version" >&2
	exit 1
fi
root="${WORKSPACE_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
file="$root/go/internal/core/worker_build.go"
pattern='^const PackageVersion = "[^"]*"$'
if [[ "$(grep -c "$pattern" "$file")" != 1 ]]; then
	echo "sync-go-version.sh: $file must declare const PackageVersion exactly once" >&2
	exit 1
fi
if [[ "${DRY_RUN:-false}" == true ]]; then
	echo "sync-go-version.sh: would set the Go PackageVersion to $version"
	exit 0
fi
# Rewrite through a temporary file and copy it back, so the file keeps its
# mode, and so neither GNU nor BSD sed's in-place flag is needed.
updated="$(mktemp)"
trap 'rm -f "$updated"' EXIT
sed "s/$pattern/const PackageVersion = \"$version\"/" "$file" >"$updated"
cat "$updated" >"$file"
