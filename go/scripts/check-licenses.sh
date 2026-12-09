#!/usr/bin/env bash
# Check the license of every Go module linked into a released binary against
# the dependency-license policy in scripts/notices/policy.go. CI runs this on
# every check-in; a release applies the same policy to the modules its
# binaries really linked when it writes their notices (package-release.sh).
#
# The modules are the ones that provide a package to mj, mj-worker or the
# voice helper on any platform a release is built for (the five targets of
# scripts/plan-release.mjs), so a module only the Windows or macOS build
# links is judged too. Listing packages compiles nothing, which is why this
# can answer for platforms the host cannot build the cgo voice helper for.
set -euo pipefail
cd "$(dirname "$0")/.."

# A module that provides a package, as path@version: the replacement where
# go.mod names one, and never this repository's own modules.
module='{{with .Module}}{{if not .Main}}{{with .Replace}}{{.Path}}@{{.Version}}{{else}}{{.Path}}@{{.Version}}{{end}}{{end}}{{end}}'

modules="$(
	for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
		export GOOS="${target%/*}" GOARCH="${target#*/}"
		CGO_ENABLED=0 go list -deps -f "$module" ./cmd/mj ./cmd/mj-worker
		# The voice helper is a module of its own and needs cgo.
		CGO_ENABLED=1 go -C voice-worker list -deps -f "$module" .
	done | sort -u
)"
printf '%s\n' "$modules" | go run ./scripts/notices -check
