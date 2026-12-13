#!/bin/sh
# Run the adjacent .script without the lifecycle shortcuts in fake-command.sh.
set -eu
if [ "${1:-} ${2:-}" = "worker read-launch" ] && [ -n "${MJ_TEST_FENCE_READ_WORKER:-}" ]; then
    MJ_TEST_FENCE_COMMAND=1 exec "$MJ_TEST_FENCE_READ_WORKER" -test.run=^TestFencedWorkerFixture$ -- "$@"
fi
case "$0" in
*/*) fake_dir=${0%/*} ;;
*) fake_dir=. ;;
esac
exec /bin/sh "$fake_dir/${0##*/}.script" "$@"
