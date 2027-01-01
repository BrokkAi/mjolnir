#!/bin/sh
# Record the canonical OpenCode executable or the tool name used on PATH.
set -eu
tool=${0##*/}
{
    printf '%s' "${tool%.sh}"
    for arg do
        printf '<%s>' "$arg"
    done
    printf '\n'
} >> "$RECORD"
