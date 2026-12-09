#!/usr/bin/env bash
# Run a genuine Claude Code import/resume cycle on a host with Podman.
# MJ_IMPORT_E2E_IMPLEMENTATION=go runs the Go build instead (scripts/import-e2e-run.sh).
# The test keeps its own store, configuration and daemon in a temporary directory.
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
real_claude_home=${CLAUDE_CONFIG_DIR:-"$HOME/.claude"}

if [[ ! -d "$real_claude_home" ]]; then
    echo "Claude home does not exist: $real_claude_home" >&2
    exit 1
fi

export CLAUDE_CONFIG_DIR="$real_claude_home"
export MJ_IMPORT_E2E_REPOSITORY="${MJ_IMPORT_E2E_REPOSITORY:-BrokkAi/mjolnir}"
export MJ_IMPORT_E2E_IMAGE="${MJ_IMPORT_E2E_IMAGE:-ghcr.io/brokkai/mjolnir/session-base:latest}"

# shellcheck source=scripts/import-e2e-run.sh
source "$repo_root/scripts/import-e2e-run.sh"
run_import_e2e imported_claude_session_resumes_natively TestImportedClaudeSessionResumesNatively
