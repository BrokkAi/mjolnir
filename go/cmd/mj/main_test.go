// Shared setup of the ports of mj-cli/tests: Cargo builds the `mj`
// executable for integration tests and names it in CARGO_BIN_EXE_mj; here
// the first test that needs it builds it once, with the identity
// go/scripts/build.sh gives a build, the mjtesthooks tag (Rust's `test-hooks`
// feature) and a development-build marker beside it, so it refuses the
// default instance as every test build does. TestMain removes it when the
// tests end.
//
// These tests run the real `mj` binary against isolated stores: a client that
// starts a real daemon, the daemon itself, and fixtures that stand in for an
// older daemon.

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// mjBuild is the `mj` executable the tests run (Rust's
// env!("CARGO_BIN_EXE_mj")) and the identity it was stamped with: what
// mj_build_id's BUILD_ID and BUILD_COMMIT_TIME are in the Rust tests.
type mjBuild struct {
	// directory holds the executable, its marker and nothing the tests keep.
	directory  string
	executable string
	// revision is the commit the build names; BuildID is the package
	// version plus it.
	revision string
	// commitTime is that commit's Unix time in seconds.
	commitTime string
	// workerInputs is the digest of the worker's committed inputs the build
	// carries: the Git tree of this Go module.
	workerInputs string
}

// workerBuildID is mj_build_id::WORKER_BUILD_ID: the identity a worker must
// carry for this `mj` to accept it.
func (b *mjBuild) workerBuildID() string { return core.PackageVersion + "+" + b.workerInputs }

// buildID is mj_build_id::BUILD_ID: the identity a daemon of this build
// publishes before the commit time and executable time.
func (b *mjBuild) buildID() string { return core.PackageVersion + "+" + b.revision }

var (
	builtMJ   mjBuild
	builtOnce sync.Once
	builtErr  error
)

// receiverSupervisor runs the supervisor role where there is one.
var receiverSupervisor func() int

// TestMain opts the test process into the shared fixtures
// (mj_core::enable_test_fixtures_on_startup!) and removes the executable the
// tests built.
func TestMain(m *testing.M) {
	// Installed as a harness's program, this binary is the stand-in harness
	// a session's worker starts (stand_in_harness_test.go); it runs no test.
	if runningAsStandInHarness() {
		os.Exit(serveStandInHarness(os.Stdin, os.Stdout))
	}
	// The receiver supervisor is this binary in another role (see
	// migrate_receiver_unix_test.go); it runs no test.
	if os.Getenv("MJ_TEST_RECEIVER_SUPERVISOR") == "1" && receiverSupervisor != nil {
		os.Exit(receiverSupervisor())
	}
	core.EnableTestFixtures()
	code := m.Run()
	if builtMJ.directory != "" {
		_ = os.RemoveAll(builtMJ.directory)
	}
	os.Exit(code)
}

// mjExecutable builds ./cmd/mj on first use and returns it. A test process
// that re-runs itself as a fixture never calls it.
func mjExecutable(t testing.TB) *mjBuild {
	t.Helper()
	builtOnce.Do(func() { builtErr = buildMJ(&builtMJ) })
	if builtErr != nil {
		t.Fatal(builtErr)
	}
	return &builtMJ
}

// buildMJ builds ./cmd/mj into a fresh directory under go/bin, as
// go/scripts/build.sh builds it: the revision, its time and the worker
// inputs of this checkout are passed with -ldflags -X because `go test`
// binaries and -buildvcs=false builds carry no VCS settings.
func buildMJ(into *mjBuild) error {
	module, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return err
	}
	git := func(args ...string) (string, error) {
		command := exec.Command("git", args...)
		command.Dir = module
		output, err := command.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return strings.TrimSpace(string(output)), nil
	}
	revision, err := git("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	commitTime, err := git("log", "-1", "--format=%ct")
	if err != nil {
		return err
	}
	// The worker input digest comes from the helper go/scripts/build.sh
	// runs, over the paths in go/worker-build-inputs.txt.
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	helper := exec.Command(python, filepath.Join(module, "scripts", "worker_build_inputs.py"),
		"--package-root", module, "--fallback-revision", revision)
	helper.Stderr = os.Stderr
	digest, err := helper.Output()
	if err != nil {
		return fmt.Errorf("worker input identity helper: %w", err)
	}
	inputs := strings.TrimSpace(string(digest))
	bin := filepath.Join(module, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return err
	}
	directory, err := os.MkdirTemp(bin, "mj-test-")
	if err != nil {
		return err
	}
	into.directory = directory
	if err := os.Mkdir(filepath.Join(directory, ".mj-development-build"), 0o777); err != nil {
		return err
	}
	const buildid = "github.com/BrokkAi/mjolnir/go/internal/buildid"
	executable := filepath.Join(directory, "mj")
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	ldflags := fmt.Sprintf("-X '%s.buildRevision=%s' -X '%s.buildCommitTime=%s' -X '%s.workerInputsID=%s'",
		buildid, revision, buildid, commitTime, buildid, inputs)
	args := []string{"build", "-buildvcs=false", "-tags", "mjtesthooks"}
	if os.Getenv("MJ_GO_DEV") == "1" {
		args = append(args, "-gcflags=all=-N -l -dwarf=false")
		ldflags = "-w " + ldflags
	}
	args = append(args, "-ldflags", ldflags, "-o", executable, "./cmd/mj")
	command := exec.Command("go", args...)
	command.Dir = module
	if os.Getenv("MJ_GO_DEV") == "1" {
		if _, ok := os.LookupEnv("GOGC"); !ok {
			command.Env = append(os.Environ(), "GOGC=400")
		}
	}
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("build mj: %w\n%s", err, output)
	}
	into.executable = executable
	into.revision = revision
	into.commitTime = commitTime
	into.workerInputs = inputs
	return nil
}
