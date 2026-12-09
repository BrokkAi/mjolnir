#!/usr/bin/env bash
# Run a genuine Kimi Code import/resume cycle on a host with Podman.
# MJ_IMPORT_E2E_IMPLEMENTATION=go runs the Go build instead (scripts/import-e2e-run.sh).
# The test keeps its own store, configuration and daemon in a temporary directory.
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
kimi_home=${KIMI_CODE_HOME:-"$HOME/.kimi-code"}

if [[ ! -d "$kimi_home" ]]; then
    echo "Kimi Code home does not exist: $kimi_home" >&2
    exit 1
fi

export KIMI_CODE_HOME="$kimi_home"
export MJ_IMPORT_E2E_KIMI_SESSION="${MJ_IMPORT_E2E_KIMI_SESSION:-session_1b6c3192-2480-48e0-8f49-4b8a1572f5b2}"
export MJ_IMPORT_E2E_KIMI_REPOSITORY="${MJ_IMPORT_E2E_KIMI_REPOSITORY:-MoonshotAI/kimi-code}"
export MJ_IMPORT_E2E_IMAGE="${MJ_IMPORT_E2E_IMAGE:-ghcr.io/brokkai/mjolnir/session-base:latest}"

# shellcheck source=scripts/import-e2e-run.sh
source "$repo_root/scripts/import-e2e-run.sh"
run_import_e2e imported_kimi_session_resumes_natively TestImportedKimiSessionResumesNatively
