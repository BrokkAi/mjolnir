#!/bin/sh
set -eu
if [ "$#" -ne 2 ] || [ "${SSH_ORIGINAL_COMMAND-}" != "$2" ]; then
    echo 'serve-bifrost: command does not match the key session' >&2
    exit 64
fi
exec python3 -B "${0%/*}/serve.py" "$1" "$2"
