#!/bin/sh
# Run a test's stand-in for a command the code under test looks up on PATH.
#
# A test installs a fake command by symlinking this file under the command's
# name and writing the behaviour beside it as "<name>.script". This file is
# checked in and is never written at run time, so no test execs a file it has
# just written -- see InstallFakeCommand in
# go/internal/core/test_hooks.go for why that matters.
#
# $0 is the symlink the caller exec'd, so its directory and name select the
# script to run. A caller usually replaces PATH with the directory holding the
# fake, so this uses only shell builtins and an absolute interpreter: dirname
# and basename would not be found.
set -eu
case "$0" in
*/*) fake_dir=${0%/*} ;;
*) fake_dir=. ;;
esac
# A stand-in worker never holds a real worker lock, so the lifecycle commands
# that ask the lock (`worker stop|liveness|holder`) find no worker running.
if [ "${1:-}" = worker ]; then
    case "${2:-}" in
    read-launch)
        if [ -n "${MJ_TEST_FENCE_READ_WORKER:-}" ]; then
            MJ_TEST_FENCE_COMMAND=1 exec "$MJ_TEST_FENCE_READ_WORKER" -test.run=^TestFencedWorkerFixture$ -- "$@"
        fi
        if [ -n "${MJ_TEST_FENCE_WORKER:-}" ]; then
            MJ_TEST_FENCE_COMMAND=1 exec "$MJ_TEST_FENCE_WORKER" -test.run=^TestFencedWorkerFixture$ -- "$@"
        fi
        ;;
    publish-launch | revoke-launch | reset-root | finish-cutover)
        if [ -n "${MJ_TEST_FENCE_WORKER:-}" ]; then
            MJ_TEST_FENCE_COMMAND=1 exec "$MJ_TEST_FENCE_WORKER" -test.run=^TestFencedWorkerFixture$ -- "$@"
        fi
        ;;
    run)
        if [ -n "${MJ_TEST_FENCE_WORKER:-}" ]; then
            MJ_TEST_FENCE_COMMAND=1 "$MJ_TEST_FENCE_WORKER" -test.run=^TestFencedWorkerFixture$ -- "$@"
        fi
        ;;
    build-id)
        # The stamped copy (fake-worker.sh) carries its build on a comment line.
        # An unstamped fake answers from its own script.
        fake_build=
        while IFS= read -r fake_line; do
            case $fake_line in '#MJ-BUILD-ID:'*) fake_build=${fake_line#'#MJ-BUILD-ID:'} ;; esac
        done <"$0"
        if [ -n "$fake_build" ]; then echo "$fake_build"; exit 0; fi
        ;;
    stop | holder) exit 0 ;;
    liveness) echo dead; exit 0 ;;
    esac
fi
exec /bin/sh "$fake_dir/${0##*/}.script" "$@"
