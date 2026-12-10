#!/usr/bin/env bash
# Runs every test of a package in its own process and lists the ones that
# fail, the ones that skip (with their reasons) and the slowest ones.
#
# usage: scripts/test-isolated.sh PACKAGE [go test build flags...]
#
# `go test` runs a package's tests in one process, so a panic, a fatal runtime
# error or the package timeout ends the run and hides every test after it.
# This is for finding out what fails on a platform that only a remote runner
# has (the macOS and Windows lanes): one run names every failing test of the
# package and prints each one's output. It also names every test that
# skipped, with the reason it gave, so a log proves which tests ran on the
# platform, and it reports each test's own time and their sum, the time the
# package's tests take one after another in a normal `go test` run. It starts
# the test binary once per test, four at a time, so it is far slower than
# `go test`; use that for ordinary runs.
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
  local out="$work/out.$name"
  if ! "$binary" -test.run "^${name}\$" -test.count=1 -test.v -test.timeout 10m >"$out" 2>&1; then
    {
      echo "=== FAILED: $name"
      tail -n 80 "$out"
    } >"$work/failed.$name"
  fi
  # With -test.v a test's log lines stream before its `--- SKIP: Name`
  # line, so keep the lines logged since the last `=== RUN` and print them
  # under the skip: they carry the reason.
  if grep -q -e '--- SKIP: ' "$out"; then
    local logged=() text
    while IFS= read -r text || [ -n "$text" ]; do
      case "$text" in
        *"=== RUN "* | *"=== CONT "* | *"=== PAUSE "* | *"=== NAME "*) logged=() ;;
        *"--- SKIP: "*)
          echo "${text#"${text%%[! ]*}"}"
          for line in ${logged[@]+"${logged[@]}"}; do
            echo "    ${line#"${line%%[! ]*}"}"
          done
          logged=()
          ;;
        *"--- PASS: "* | *"--- FAIL: "*) logged=() ;;
        " "*) logged=("${logged[@]: -3}" "$text") ;;
      esac
    done <"$out" >"$work/skipped.$name"
  fi
  # The top-level result line, `--- PASS: Name (12.34s)`, gives its time.
  local line
  line="$(grep -e "^--- [A-Z]*: $name (" "$out" | tail -n 1)" || true
  if [ -n "$line" ]; then
    line="${line##*(}"
    echo "${line%s)}" >"$work/time.$name"
  fi
  rm -f "$out"
}
export -f run_one
export binary work
xargs -P 4 -I '{}' bash -c 'run_one "$1"' _ '{}' <"$work/names"

# A glob, not find or sort: on a Windows runner those names can resolve to
# the Windows programs.
shopt -s nullglob

skipped=("$work"/skipped.*)
if [ "${#skipped[@]}" -ne 0 ]; then
  echo "skipped tests of $package (${#skipped[@]}):" >&2
  cat "${skipped[@]}" >&2
fi

# Times in hundredths of a second, so bash's integer arithmetic can add and
# rank them.
total=0
slowest=()
for file in "$work"/time.*; do
  seconds="$(<"$file")"
  whole="${seconds%%.*}"
  fraction="${seconds#*.}00"
  [ "$whole" = "$seconds" ] && fraction=00
  hundredths=$((10#$whole * 100 + 10#${fraction:0:2}))
  total=$((total + hundredths))
  slowest+=("$hundredths ${file##*/time.}")
done
ranked=()
for entry in ${slowest[@]+"${slowest[@]}"}; do
  placed=0
  next=()
  for other in ${ranked[@]+"${ranked[@]}"}; do
    if [ "$placed" -eq 0 ] && [ "${entry%% *}" -gt "${other%% *}" ]; then
      next+=("$entry")
      placed=1
    fi
    next+=("$other")
  done
  [ "$placed" -eq 0 ] && next+=("$entry")
  ranked=("${next[@]:0:10}")
done
echo "tests of $package take $((total / 100))s one after another; the slowest:" >&2
for entry in ${ranked[@]+"${ranked[@]}"}; do
  echo "  $((${entry%% *} / 100))s ${entry#* }" >&2
done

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
