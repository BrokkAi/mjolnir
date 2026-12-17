#!/usr/bin/env bash
# Runs a command with MJ_TEST_DATABASE_URL naming a throwaway PostgreSQL
# server, and removes the server afterwards.
#
# usage: go/scripts/with-test-postgres.sh COMMAND [ARG...]
#   go/scripts/with-test-postgres.sh go/scripts/go-dev test ./internal/store
#
# An MJ_TEST_DATABASE_URL that is already set is used as it is. Otherwise the
# server programs are taken from PG_BINDIR, PATH, or the newest version under
# the places Debian, Homebrew and the Windows installer put them. The server
# listens on a free loopback port and does not sync to disk: it is for tests.
# Its files are in PG_TEST_DIR, or the usual temporary directory.
set -euo pipefail

if [ "$#" -eq 0 ]; then
  echo "usage: $0 COMMAND [ARG...]" >&2
  exit 2
fi
if [ -n "${MJ_TEST_DATABASE_URL:-}" ]; then
  exec "$@"
fi

bindir="${PG_BINDIR:-}"
if [ -z "$bindir" ] && command -v initdb >/dev/null && command -v pg_ctl >/dev/null; then
  bindir="$(dirname "$(command -v initdb)")"
fi
if [ -z "$bindir" ]; then
  for candidate in /usr/lib/postgresql/*/bin /opt/homebrew/opt/postgresql@*/bin \
    /usr/local/opt/postgresql@*/bin "/c/Program Files/PostgreSQL"/*/bin; do
    if [ -x "$candidate/initdb" ] || [ -x "$candidate/initdb.exe" ]; then
      bindir="$candidate"
    fi
  done
fi
if [ -z "$bindir" ]; then
  echo "no PostgreSQL server programs found; install PostgreSQL 16 or newer (Debian: apt install postgresql; macOS: brew install postgresql@16), or set PG_BINDIR" >&2
  exit 1
fi

# The server refuses to run as root, so root hands it to another account.
as_server() { "$@"; }
if [ "$(id -u)" = 0 ]; then
  account="${PG_TEST_USER:-postgres}"
  if ! id "$account" >/dev/null 2>&1; then
    echo "PostgreSQL does not run as root and there is no account $account; set PG_TEST_USER" >&2
    exit 1
  fi
  as_server() { (cd / && env -u BASH_ENV setpriv --reuid "$account" --regid "$(id -g "$account")" --clear-groups "$@"); }
fi

root="$(mktemp -d "${PG_TEST_DIR:-${TMPDIR:-/tmp}}/mj-test-postgres.XXXXXX")"
cleanup() {
  as_server "$bindir/pg_ctl" -D "$root/data" -m immediate -w stop >/dev/null 2>&1 || true
  rm -rf "$root"
}
trap cleanup EXIT
if [ "$(id -u)" = 0 ]; then
  chown "$account" "$root"
fi

as_server "$bindir/initdb" -D "$root/data" -U mj -A trust -E UTF8 --locale=C --no-sync >/dev/null
port="$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')"
options="-c listen_addresses=127.0.0.1 -c port=$port -c unix_socket_directories= -c max_connections=500"
options="$options -c fsync=off -c synchronous_commit=off -c full_page_writes=off"
# Thousands of test schemas fill a container's 64 MB /dev/shm, and the server
# then crashes. Plain files have room.
if [ "$(uname -s)" = Linux ]; then
  options="$options -c dynamic_shared_memory_type=mmap"
fi
if ! as_server "$bindir/pg_ctl" -D "$root/data" -l "$root/log" -o "$options" -w start >/dev/null; then
  cat "$root/log" >&2
  exit 1
fi

export MJ_TEST_DATABASE_URL="postgres://mj@127.0.0.1:$port/postgres?sslmode=disable"
status=0
"$@" || status=$?
exit "$status"
