#!/bin/sh
set -eu
if [ "$#" -ne 2 ] || [ "${SSH_ORIGINAL_COMMAND-}" != "$2" ]; then
    echo 'serve-bifrost: command does not match the key session' >&2
    exit 64
fi
: "${XDG_RUNTIME_DIR:=/run/user/$(id -u)}"
: "${DBUS_SESSION_BUS_ADDRESS:=unix:path=${XDG_RUNTIME_DIR}/bus}"
export XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS
case "$DBUS_SESSION_BUS_ADDRESS" in
    unix:path=*)
        bus_socket=${DBUS_SESSION_BUS_ADDRESS#unix:path=}
        bus_socket=${bus_socket%%,*}
        bus_socket=${bus_socket%%;*}
        ;;
    *)
        echo "serve-bifrost: cannot locate the user bus socket from DBUS_SESSION_BUS_ADDRESS=$DBUS_SESSION_BUS_ADDRESS" >&2
        exit 1
        ;;
esac
if [ ! -S "$bus_socket" ]; then
    echo "serve-bifrost: user bus socket $bus_socket is missing; run loginctl enable-linger $(id -un)" >&2
    exit 1
fi
exec python3 -B "${0%/*}/serve.py" "$1" "$2"
