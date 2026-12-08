#!/usr/bin/env bash
# Runs one shard of a package's tests.
#
# usage: scripts/test-shard.sh SHARD SHARDS PACKAGE [go test flags...]
#
# The package's top-level tests are sorted by name and dealt out round robin, so
# shard K of N (K counts from 0) runs every test whose position is K modulo N.
# The same command line gives every shard the same list, and the shards together
# run every test once. The Go workflow uses this to split the packages that
# take too long on one runner under the race detector (go.yml); run it the
# same way locally to reproduce a shard:
#
#   scripts/test-shard.sh 2 4 ./internal/worker -race -count=1 -timeout 60m
set -euo pipefail

if [ "$#" -lt 3 ]; then
  echo "usage: $0 SHARD SHARDS PACKAGE [go test flags...]" >&2
  exit 2
fi
shard="$1"
shards="$2"
package="$3"
shift 3

# -list builds the test binary with the same flags the run uses, so the run
# below reuses that build. Its other output lines ("ok  pkg  0.01s") do not
# start with Test or Example.
names="$(go test "$@" -list '^(Test|Example)' "$package" | grep -E '^(Test|Example)' | sort |
  awk -v n="$shards" -v k="$shard" '(NR - 1) % n == k')"
if [ -z "$names" ]; then
  echo "shard $shard of $shards has no tests in $package" >&2
  exit 1
fi
count="$(printf '%s\n' "$names" | wc -l)"
echo "shard $shard of $shards runs $count tests of $package" >&2
run="^($(printf '%s\n' "$names" | paste -sd '|' -))\$"
exec go test "$@" -run "$run" "$package"
