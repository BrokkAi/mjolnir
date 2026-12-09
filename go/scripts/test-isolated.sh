#!/usr/bin/env bash
# Runs every test of a package in its own process and lists the ones that fail.
#
# usage: scripts/test-isolated.sh PACKAGE [go test build flags...]
#
# `go test` runs a package's tests in one process, so a panic, a fatal runtime
# error or the package timeout ends the run and hides every test after it.
# This is for finding out what fails on a platform that only a remote runner
# has (the macOS and Windows lanes): one run names every failing test of the
# package and prints each one's output. It starts the test binary once per
# test, four at a time, so it is far slower than `go test`; use that for
# ordinary runs.
#
#   scripts/test-isolated.sh ./internal/worker
set -euo pipefail

if [ "$#" -lt 1 ]; then
  echo "usage: $0 PACKAGE [go test build flags...]" >&2
  exit 2
fi
package="$1"
shift

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
binary="$work/package.test$(go env GOEXE)"
go test -c -o "$binary" "$@" "$package"
if [ ! -e "$binary" ]; then
  echo "$package has no tests" >&2
  exit 0
fi
# A test binary expects its package directory as the working directory.
cd "$(go list -f '{{.Dir}}' "$package")"
"$binary" -test.list '^(Test|Example)' | grep -E '^(Test|Example)' >"$work/names"
count="$(wc -l <"$work/names" | tr -d ' ')"
echo "running the $count tests of $package one process each" >&2

run_one() {
  local name="$1"
  if ! "$binary" -test.run "^${name}\$" -test.count=1 -test.timeout 10m >"$work/out.$name" 2>&1; then
    {
      echo "=== FAILED: $name"
      tail -n 80 "$work/out.$name"
    } >"$work/failed.$name"
  fi
  rm -f "$work/out.$name"
}
export -f run_one
export binary work
xargs -P 4 -I '{}' bash -c 'run_one "$1"' _ '{}' <"$work/names"

# A glob, not find or sort: on a Windows runner those names can resolve to
# the Windows programs.
shopt -s nullglob
failed=("$work"/failed.*)
if [ "${#failed[@]}" -eq 0 ]; then
  echo "all $count tests of $package passed" >&2
  exit 0
fi
cat "${failed[@]}"
echo "failing tests of $package:" >&2
for file in "${failed[@]}"; do
  echo "  ${file##*/failed.}" >&2
done
exit 1
