# shellcheck shell=bash
# Sourced by the test-*import-e2e.sh scripts: build the worker the chosen
# implementation needs and run one harness's import/resume test.
#
# MJ_IMPORT_E2E_IMPLEMENTATION picks the build under test: rust (the default)
# runs mj-cli/tests/import_e2e.rs, go runs go/cmd/mj/import_e2e_test.go.

# run_import_e2e RUST_TEST GO_TEST runs RUST_TEST or GO_TEST from
# $repo_root, which the sourcing script sets.
run_import_e2e() {
    local rust_test=$1 go_test=$2
    cd "${repo_root:?the sourcing script sets repo_root}" || exit
    case "${MJ_IMPORT_E2E_IMPLEMENTATION:-rust}" in
    rust)
        export MJ_WORKER_BINARY="${MJ_WORKER_BINARY:-$repo_root/target/worker/x86_64-unknown-linux-musl/debug/mj-worker}"
        if [[ ! -x "$MJ_WORKER_BINARY" ]]; then
            cargo build --target-dir target/worker --target x86_64-unknown-linux-musl -p brokk-mj-worker --bin mj-worker
        fi
        cargo test -p brokk-mjolnir --test import_e2e "$rust_test" -- --ignored --nocapture
        ;;
    go)
        # The test's own mj carries this checkout's worker stamp and refuses a
        # worker built from any other commit, so build both from this one
        # (quick when nothing changed) unless a worker was named.
        if [[ -z "${MJ_WORKER_BINARY:-}" ]]; then
            go/scripts/build.sh
            export MJ_WORKER_BINARY="$repo_root/go/bin/mj-worker"
        fi
        MJ_TEST_INCLUDE_IGNORED=1 go/scripts/go-dev test -count=1 -v -timeout 40m -run "^${go_test}\$" ./cmd/mj/
        ;;
    *)
        echo "MJ_IMPORT_E2E_IMPLEMENTATION must be rust or go, not ${MJ_IMPORT_E2E_IMPLEMENTATION}" >&2
        exit 2
        ;;
    esac
}
