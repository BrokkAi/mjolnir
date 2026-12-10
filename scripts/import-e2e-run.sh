# shellcheck shell=bash
# Sourced by the test-*import-e2e.sh scripts: build the worker the test needs
# and run one harness's import/resume test, go/cmd/mj/import_e2e_test.go.

# run_import_e2e GO_TEST runs GO_TEST from $repo_root, which the sourcing
# script sets.
run_import_e2e() {
    local go_test=$1
    cd "${repo_root:?the sourcing script sets repo_root}" || exit
    # The test's own mj carries this checkout's worker stamp and refuses a
    # worker built from any other commit, so build both from this one (quick
    # when nothing changed) unless a worker was named.
    if [[ -z "${MJ_WORKER_BINARY:-}" ]]; then
        go/scripts/build.sh
        export MJ_WORKER_BINARY="$repo_root/go/bin/mj-worker"
    fi
    MJ_TEST_INCLUDE_IGNORED=1 go/scripts/go-dev test -count=1 -v -timeout 40m -run "^${go_test}\$" ./cmd/mj/
}
