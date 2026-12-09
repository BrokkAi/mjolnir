# shellcheck shell=bash
# Sourced by the test-*import-e2e.sh scripts: build the worker the test needs
# and run one harness's import/resume test, go/cmd/mj/import_e2e_test.go.
#
# MJ_IMPORT_E2E_IMPLEMENTATION used to pick the Rust or the Go build. Only the
# Go build remains, so `go` (or unset) is the one value it accepts.

# run_import_e2e GO_TEST runs GO_TEST from $repo_root, which the sourcing
# script sets.
run_import_e2e() {
    local go_test=$1
    cd "${repo_root:?the sourcing script sets repo_root}" || exit
    if [[ "${MJ_IMPORT_E2E_IMPLEMENTATION:-go}" != go ]]; then
        echo "MJ_IMPORT_E2E_IMPLEMENTATION=${MJ_IMPORT_E2E_IMPLEMENTATION} is not available: the Rust build was removed, and these tests run the Go build" >&2
        exit 2
    fi
    # The test's own mj carries this checkout's worker stamp and refuses a
    # worker built from any other commit, so build both from this one (quick
    # when nothing changed) unless a worker was named.
    if [[ -z "${MJ_WORKER_BINARY:-}" ]]; then
        go/scripts/build.sh
        export MJ_WORKER_BINARY="$repo_root/go/bin/mj-worker"
    fi
    MJ_TEST_INCLUDE_IGNORED=1 go/scripts/go-dev test -count=1 -v -timeout 40m -run "^${go_test}\$" ./cmd/mj/
}
